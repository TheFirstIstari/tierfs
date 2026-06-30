package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

type Config struct {
	PollInterval time.Duration `json:"poll_interval"`
	Tiers        []Tier        `json:"tiers"`
	PoolMount    string        `json:"pool_mount"`
	MergerfsBin  string        `json:"mergerfs_bin"`
	Prefetch     int           `json:"prefetch"` // ponytail: how many sequential siblings to promote, 0=off
	APIAddr      string        `json:"api_addr"` // ponytail: empty=off
}

type Tier struct {
	Name      string        `json:"name"`
	Path      string        `json:"path"`
	Threshold time.Duration `json:"threshold"`
}

// ponytail: global state for API endpoint, atomic for lock-free reads from HTTP handler
var (
	lastCycleTime time.Time
	totalMigrated atomic.Int64
	configSnap     *Config
)

func main() {
	cfgPath := "config.json"
	if len(os.Args) > 1 {
		cfgPath = os.Args[1]
	}

	cfg, err := loadConfig(cfgPath)
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	configSnap = cfg

	log.Printf("tierfs started: %d tiers, poll %s", len(cfg.Tiers), cfg.PollInterval)

	if err := mountPool(cfg); err != nil {
		log.Fatalf("mount: %v", err)
	}
	defer unmountPool(cfg)

	// ponytail: prefetch channel, buffered to avoid blocking tier cycle
	prefetchCh := make(chan prefetchReq, 64)
	if cfg.Prefetch > 0 {
		go prefetchWorker(cfg, prefetchCh)
	}

	if cfg.APIAddr != "" {
		go serveAPI(cfg, prefetchCh)
	}

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)

	ticker := time.NewTicker(cfg.PollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-stop:
			log.Println("shutting down")
			return
		case <-ticker.C:
			if err := runTierCycle(cfg, prefetchCh); err != nil {
				log.Printf("tier cycle error: %v", err)
			}
			lastCycleTime = time.Now()
		}
	}
}

func loadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, err
	}
	if cfg.PollInterval == 0 {
		cfg.PollInterval = 10 * time.Minute
	}
	if cfg.MergerfsBin == "" {
		cfg.MergerfsBin = "mergerfs"
	}
	return &cfg, nil
}

func mountPool(cfg *Config) error {
	if _, err := os.Stat(cfg.PoolMount); os.IsNotExist(err) {
		if err := os.MkdirAll(cfg.PoolMount, 0755); err != nil {
			return err
		}
	}
	if mounted, _ := isMounted(cfg.PoolMount); mounted {
		log.Printf("pool already mounted at %s", cfg.PoolMount)
		return nil
	}
	branches := make([]string, len(cfg.Tiers))
	for i, t := range cfg.Tiers {
		branches[i] = t.Path
	}
	args := []string{
		"-o", "category.create=epmfs,dropcacheonclose=true",
		strings.Join(branches, ":"), cfg.PoolMount,
	}
	cmd := exec.Command(cfg.MergerfsBin, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	log.Printf("mounting: %s %v", cfg.MergerfsBin, args)
	return cmd.Run()
}

func unmountPool(cfg *Config) {
	exec.Command("fusermount", "-u", cfg.PoolMount).Run()
	log.Printf("unmounted %s", cfg.PoolMount)
}

func isMounted(path string) (bool, error) {
	data, err := os.ReadFile("/proc/mounts")
	if err != nil {
		return false, err
	}
	return bytes.Contains(data, []byte(" "+path+" ")), nil
}

// ponytail: parallel scan per tier, sequential within. WaitGroup, not per-file goroutines.
func runTierCycle(cfg *Config, prefetchCh chan<- prefetchReq) error {
	now := time.Now()
	cycleMigrated := 0

	var wg sync.WaitGroup
	var mu sync.Mutex

	for i := range cfg.Tiers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			tier := cfg.Tiers[idx]
			localMigrated := 0

			filepath.WalkDir(tier.Path, func(path string, d os.DirEntry, err error) error {
				if err != nil || d.IsDir() {
					return nil
				}

				info, err := d.Info()
				if err != nil {
					return nil
				}

				atime := getAtime(info)
				age := now.Sub(atime)

				targetTier := -1
				// ponytail: promote to highest tier whose threshold the file meets
				for j := 0; j < idx; j++ {
					if age < cfg.Tiers[j].Threshold {
						targetTier = j
						break
					}
				}
				// demote: file exceeds own tier's threshold
				if targetTier == -1 && age > cfg.Tiers[idx].Threshold && idx < len(cfg.Tiers)-1 {
					targetTier = idx + 1
				}

				if targetTier == -1 {
					return nil
				}

				rel, err := filepath.Rel(tier.Path, path)
				if err != nil {
					return nil
				}
				dst := filepath.Join(cfg.Tiers[targetTier].Path, rel)
				if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
					log.Printf("mkdir: %v", err)
					return nil
				}

				if err := os.Rename(path, dst); err != nil {
					log.Printf("migrate %s -> %s: %v", rel, cfg.Tiers[targetTier].Name, err)
					return nil
				}

				localMigrated++
				log.Printf("migrated %s: %s -> %s", rel, cfg.Tiers[idx].Name, cfg.Tiers[targetTier].Name)

				// ponytail: prefetch sequential siblings after promotion to hot
				if cfg.Prefetch > 0 && targetTier == 0 {
					prefetchCh <- prefetchReq{basePath: tier.Path, relPath: rel, srcTierIdx: idx}
				}

				return nil
			})

			mu.Lock()
			cycleMigrated += localMigrated
			mu.Unlock()
		}(i)
	}

	wg.Wait()
	totalMigrated.Add(int64(cycleMigrated))
	log.Printf("cycle done: %d migrated", cycleMigrated)
	return nil
}

// --- Prefetch ---

type prefetchReq struct {
	basePath   string
	relPath    string
	srcTierIdx int
}

// ponytail: sequential heuristic — if IMAGES/0042/file.pdf is promoted, preload 0043..0042+prefetch
func prefetchWorker(cfg *Config, ch <-chan prefetchReq) {
	for req := range ch {
		dir := filepath.Dir(req.relPath)
		base := filepath.Base(dir)
		ext := filepath.Base(req.relPath)

		// ponytail: only numeric directory names qualify for sequential prefetch
		var seq int
		if _, err := fmt.Sscanf(base, "%d", &seq); err != nil {
			continue
		}

		parent := filepath.Dir(dir)
		for n := 1; n <= cfg.Prefetch; n++ {
			next := fmt.Sprintf("%04d", seq+n)
			nextDir := filepath.Join(cfg.Tiers[req.srcTierIdx].Path, parent, next)
			// ponytail: stat to confirm it exists before migrating
			if entries, err := os.ReadDir(nextDir); err == nil && len(entries) > 0 {
				dstDir := filepath.Join(cfg.Tiers[0].Path, parent, next)
				if err := os.MkdirAll(dstDir, 0755); err != nil {
					continue
				}
				for _, e := range entries {
					if e.IsDir() {
						continue
					}
					src := filepath.Join(nextDir, e.Name())
					dst := filepath.Join(dstDir, e.Name())
					if err := os.Rename(src, dst); err == nil {
						log.Printf("prefetched %s/%s", next, e.Name())
					}
				}
			}
		}
		// ponytail: skip unrecognized name, not a sequential directory
		_ = ext
	}
}

// --- API ---

// ponytail: stdlib net/http, no router lib. Two endpoints: /status, /metrics
func serveAPI(cfg *Config, prefetchCh chan<- prefetchReq) {
	mux := http.NewServeMux()
	mux.HandleFunc("/status", func(w http.ResponseWriter, r *http.Request) {
		type tierStatus struct {
			Name string `json:"name"`
			Path string `json:"path"`
		}
		status := struct {
			Tiers        []tierStatus `json:"tiers"`
			PoolMount    string       `json:"pool_mount"`
			LastCycle    string       `json:"last_cycle"`
			TotalMigrated int64       `json:"total_migrated"`
		}{
			PoolMount:    cfg.PoolMount,
			LastCycle:    lastCycleTime.Format(time.RFC3339),
			TotalMigrated: totalMigrated.Load(),
		}
		for _, t := range cfg.Tiers {
			status.Tiers = append(status.Tiers, tierStatus{Name: t.Name, Path: t.Path})
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(status)
	})
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "tierfs_total_migrated %d\n", totalMigrated.Load())
		fmt.Fprintf(w, "tierfs_last_cycle_timestamp %d\n", lastCycleTime.Unix())
	})
	log.Printf("API listening on %s", cfg.APIAddr)
	log.Fatal(http.ListenAndServe(cfg.APIAddr, mux))
}

// --- Helpers ---

// ponytail: atime unreliable on noatime mounts — README documents this
func getAtime(info os.FileInfo) time.Time {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		return time.Unix(stat.Atim.Sec, stat.Atim.Nsec)
	}
	return info.ModTime()
}
