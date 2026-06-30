# tierfs

Tiered storage daemon. Promotes hot, demotes cold, prefetches what's next. Sits on top of [MergerFS](https://github.com/trapexit/mergerfs).

## Why

No existing tool does automated tiered migration across heterogeneous storage. MergerFS pools but doesn't migrate. Syncthing duplicates. Ceph needs enterprise hardware. tierfs fills the gap.

## How it works

1. **MergerFS** presents a unified view of all storage branches
2. **tierfs** polls `atime` on files and migrates them between tiers:
   - **Hot** (SSD) — actively accessed data
   - **Warm** (NVMe) — recently accessed
   - **Cold** (HDD) — archive, not accessed in N days
3. Files move up when accessed, down when idle. One mount point, zero duplication.

## Requirements

- Linux (FUSE + atime support)
- [MergerFS](https://github.com/trapexit/mergerfs) installed
- Go 1.21+

## Build

```bash
go build -o tierfs .
```

## Run

```bash
./tierfs config.json
```

## Config

```json
{
  "poll_interval": "10m",
  "pool_mount": "/mnt/pool",
  "mergerfs_bin": "mergerfs",
  "tiers": [
    {"name": "hot",  "path": "/mnt/hot",  "threshold": "1h"},
    {"name": "warm", "path": "/mnt/warm",  "threshold": "168h"},
    {"name": "cold", "path": "/mnt/cold",  "threshold": "720h"}
  ]
}
```

- `threshold`: promote to this tier if `atime` is within this duration. Tiers ordered hot→cold.
- `poll_interval`: how often to scan.

## Testing

```bash
# Spin up 3 simulated nodes with MergerFS + tierfs in Podman
podman-compose -f test/docker-compose.yml up
```

See [test/](test/) for the test harness.

## License

MIT
