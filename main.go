package main

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// Config defines tier paths and thresholds.
type Config struct {
	PollInterval time.Duration `json:"poll_interval"`
	Tiers       []Tier        `json:"tiers"`
	PoolMount   string        `json:"pool_mount"`
	MergerfsBin string        `json:"mergerfs_bin"`
}

type Tier struct {
	Name      string        `json:"name"`
	Path      string        `json:"path"`
	Threshold time.Duration `json:"threshold"` // promote if atime within this
}

func main() {
	cfgPath := "config.json"
	if len(os.Args) > 1 {
		cfgPath = os.Args[1]
	}

	cfg, err := loadConfig(cfgPath)
	if err != nil {
		log.Fatalf("config: %v", err)
	}

	log.Printf("tierfs started: %d tiers, poll %s", len(cfg.Tiers), cfg.PollInterval)

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)

	// ponytail: mount mergerfs on startup, unmount on exit
	if err := mountPool(cfg); err != nil {
		log.Fatalf("mount: %v", err)
	}
	defer unmountPool(cfg)

	ticker := time.NewTicker(cfg.PollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-stop:
			log.Println("shutting down")
			return
		case <-ticker.C:
			if err := runTierCycle(cfg); err != nil {
				log.Printf("tier cycle error: %v", err)
			}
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
	// ponytail: skip mount if already mounted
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
		branchesToArg(branches), cfg.PoolMount,
	}
	cmd := exec.Command(cfg.MergerfsBin, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	log.Printf("mounting: %s %v", cfg.MergerfsBin, args)
	return cmd.Run()
}

func unmountPool(cfg *Config) {
	cmd := exec.Command("fusermount", "-u", cfg.PoolMount)
	cmd.Run() // ponytail: best-effort unmount
	log.Printf("unmounted %s", cfg.PoolMount)
}

func isMounted(path string) (bool, error) {
	data, err := os.ReadFile("/proc/mounts")
	if err != nil {
		return false, err
	}
	// ponytail: naive grep, fine for <=3 mounts
	target := " " + path + " "
	return bytesContains(data, []byte(target)), nil
}

func bytesContains(hay, needle []byte) bool {
	for i := 0; i <= len(hay)-len(needle); i++ {
		if string(hay[i:i+len(needle)]) == string(needle) {
			return true
		}
	}
	return false
}

func branchesToArg(branches []string) string {
	result := ""
	for i, b := range branches {
		if i > 0 {
			result += ":"
		}
		result += b
	}
	return result
}

// runTierCycle scans all tiers and migrates files based on atime.
// ponytail: single-pass sequential scan, parallel if throughput matters
func runTierCycle(cfg *Config) error {
	now := time.Now()
	var mu sync.Mutex
	migrated := 0

	for i, tier := range cfg.Tiers {
		// Tiers ordered hot→cold. Promote if atime is recent enough for a higher tier.
		// Scan this tier's files, check if they should move up or down.
		err := filepath.WalkDir(tier.Path, func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}

			info, err := d.Info()
			if err != nil {
				return nil
			}

			atime := getAtime(info)
			age := now.Sub(atime)

			// Find target tier
			targetTier := -1
			for j, t := range cfg.Tiers {
				if j == i {
					continue
				}
				if age < t.Threshold && j < i {
					// File is hotter than this tier — promote up (lower index)
					targetTier = j
					break
				}
			}
			// ponytail: demotion = file older than own tier's threshold and a colder tier exists
			if targetTier == -1 && age > cfg.Tiers[i].Threshold && i < len(cfg.Tiers)-1 {
				targetTier = i + 1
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

			// ponytail: rename across mounts = copy+delete, same mount = instant
			if err := os.Rename(path, dst); err != nil {
				log.Printf("migrate %s → %s: %v", rel, cfg.Tiers[targetTier].Name, err)
				return nil
			}

			mu.Lock()
			migrated++
			mu.Unlock()
			log.Printf("migrated %s: %s → %s", rel, cfg.Tiers[i].Name, cfg.Tiers[targetTier].Name)
			return nil
		})
		if err != nil {
			log.Printf("walk %s: %v", tier.Name, err)
		}
	}

	log.Printf("cycle done: %d migrated", migrated)
	return nil
}

// getAtime extracts access time from FileInfo.
// ponytail: atime is unreliable on noatime mounts — document this
func getAtime(info os.FileInfo) time.Time {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		return time.Unix(stat.Atim.Sec, stat.Atim.Nsec)
	}
	return info.ModTime()
}
