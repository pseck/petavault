# PetaVault — Software-Defined 1M GB (1 PB) Cloud Storage

PetaVault is a completely software-defined cloud storage server, erasure-coded storage engine, and CLI provisioning toolkit designed to manage pools up to **1,000,000 GB (1 PB)** and beyond on standard commodity OS filesystems — with zero hardware RAID controllers and zero external dependencies.

## Key Capabilities

- **Pure Software-Defined Storage Pool**: Pools arbitrary local directories, mounted XFS/ext4/ZFS drives, or thin-provisioned virtual volumes into a unified 1,000,000 GB (1 PB) logical capacity pool.
- **GF(2^8) Cauchy Reed-Solomon Erasure Coding**: Arbitrary `K+M` profiles (`4+2`, `8+2`, `8+4`, `12+4`, `16+4`) up to 256 shards. Survives up to `M` simultaneous volume failures while serving reads uninterrupted via on-the-fly shard reconstruction.
- **Content-Addressed Deduplication & Compression**: 4–64 MiB chunking with SHA-256 global deduplication, smart zlib compression (automatically skipped for incompressible media), and zero-copy cloning.
- **AES-256-GCM Encryption at Rest & Bit-Rot Protection**: Per-chunk authenticated encryption, per-shard SHA-256 checksums, full integrity scrubbing (`petavault scrub`), and automatic Reed-Solomon self-healing (`petavault heal`).
- **Crash-Safe WAL + Atomic Snapshot Catalog**: Append-only fsync'd Write-Ahead Log with automatic atomic snapshot compaction.
- **Dual Access**:
  - **S3-Compatible Object Storage API** (`:9000` and `/s3/`): `ListBuckets`, `CreateBucket`, `DeleteBucket`, `ListObjectsV2`, `PutObject`, `GetObject` (with HTTP Range `206`), `HeadObject`, `CopyObject`, `DeleteObject`, Multipart Upload, and optional AWS Signature V4 auth.
  - **Embedded Web Drive & Ops UI** (`:8080`): Drag-and-drop file explorer, inline previews, expiring public share links (`/share/<token>`), live volume fault simulation, one-click scrub/heal, interactive 1 PB architecture planner, and S3 connection snippets.

## Quick Start

```bash
# 1. Build single static binary (zero external dependencies)
go build -o bin/petavault ./cmd/petavault

# 2. Initialize a 1,000,000 GB (1 PB) software-defined pool (10 volumes, RS 8+2)
./bin/petavault init --dir ./vault-1pb --capacity-gb 1000000 --profile balanced

# 3. Start Web Drive UI (:8080) and S3-compatible API (:9000)
./bin/petavault serve --dir ./vault-1pb --addr :8080 --s3-addr :9000
```

## CLI Toolkit Examples

```bash
# Plan a 1 PB deployment (e.g. 16+4 ultra-density on 22 TB drives)
./bin/petavault plan --capacity-gb 1000000 --data-shards 16 --parity-shards 4 --drive-gb 22000

# Generate production Linux deployment bundle (bash XFS mount script, systemd, Docker Compose, Nginx)
./bin/petavault provision --out ./deploy-1pb --capacity-gb 1000000 --data-shards 8 --parity-shards 2

# Upload, download, inspect status, and test fault tolerance
./bin/petavault put --dir ./vault-1pb ./myfile.bin drive/backups/myfile.bin
./bin/petavault pool offline --dir ./vault-1pb vol-01
./bin/petavault pool offline --dir ./vault-1pb vol-02
./bin/petavault get --dir ./vault-1pb drive/backups/myfile.bin ./recovered.bin   # Still works!
./bin/petavault pool online --dir ./vault-1pb vol-01
./bin/petavault pool online --dir ./vault-1pb vol-02
./bin/petavault scrub --dir ./vault-1pb
./bin/petavault heal --dir ./vault-1pb

# Run local Reed-Solomon + AES-256-GCM throughput benchmark
./bin/petavault bench --size-mb 32 --data-shards 8 --parity-shards 2
```
