package main

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"petavault/internal/erasure"
	"petavault/internal/provision"
	"petavault/internal/server"
	"petavault/internal/storage"
)

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(0)
	}

	cmd := os.Args[1]
	args := os.Args[2:]

	var err error
	switch cmd {
	case "init":
		err = cmdInit(args)
	case "serve":
		err = cmdServe(args)
	case "status":
		err = cmdStatus(args)
	case "pool":
		err = cmdPool(args)
	case "bucket":
		err = cmdBucket(args)
	case "ls":
		err = cmdListObjects(args)
	case "put":
		err = cmdPutObject(args)
	case "get":
		err = cmdGetObject(args)
	case "rm":
		err = cmdDeleteObject(args)
	case "scrub":
		err = cmdScrub(args)
	case "heal":
		err = cmdHeal(args)
	case "plan":
		err = cmdPlan(args)
	case "provision":
		err = cmdProvision(args)
	case "bench":
		err = cmdBench(args)
	case "help", "-h", "--help":
		printUsage()
	default:
		fmt.Fprintf(os.Stderr, "Unknown command: %s\n\n", cmd)
		printUsage()
		os.Exit(1)
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Print(`PetaVault — Software-Defined 1M GB (1 PB) Cloud Storage Server & CLI Toolkit

Usage:
  petavault <command> [flags]

Core Commands:
  init        Initialize a software-defined 1,000,000 GB (1 PB) storage pool
  serve       Start Web Drive UI (:8080) and S3-compatible Object API (:9000)
  status      Display live pool capacity, dedup, compression, and volume health
  pool        Manage volumes (add-volume, offline, online, bitrot)
  bucket      Manage buckets (ls, create, rm)
  ls          List objects inside a bucket
  put         Upload a local file into the erasure-coded pool
  get         Download an object (with on-the-fly Reed-Solomon recovery)
  rm          Delete an object and garbage-collect unreferenced chunks
  scrub       Run full SHA-256 bit-rot integrity scan across all shards
  heal        Reconstruct missing or corrupted shards using Reed-Solomon parity
  plan        Calculate a 1 PB software-defined storage architecture plan
  provision   Generate Linux deployment bundle (bash, systemd, docker-compose, nginx)
  bench       Benchmark local Reed-Solomon + compression + AES-256-GCM throughput

Run "petavault <command> -h" for detailed flags.
`)
}

func cmdInit(args []string) error {
	fs := flag.NewFlagSet("init", flag.ExitOnError)
	dir := fs.String("dir", "./vault-1pb", "Pool root directory")
	name := fs.String("name", "petavault-1pb", "Pool name")
	capGB := fs.Uint64("capacity-gb", 1_000_000, "Target usable capacity in GB (default 1,000,000 GB = 1 PB)")
	profile := fs.String("profile", "balanced", "Erasure profile preset: compact (4+2), balanced (8+2), high-durability (8+4), ultra-density (16+4)")
	dataShards := fs.Int("data-shards", 0, "Override Reed-Solomon data shards K")
	parityShards := fs.Int("parity-shards", 0, "Override Reed-Solomon parity shards M")
	volCount := fs.Int("volumes", 0, "Number of software volumes (defaults to K+M)")
	volPaths := fs.String("volume-paths", "", "Comma-separated custom volume directories / mounted disks")
	chunkMB := fs.Int("chunk-mb", 4, "Chunk size in MiB")
	noComp := fs.Bool("no-compress", false, "Disable zlib compression")
	noEnc := fs.Bool("no-encrypt", false, "Disable AES-256-GCM encryption at rest")
	requireAuth := fs.Bool("require-s3-auth", false, "Enforce AWS SigV4 authentication on the S3 endpoint")
	_ = fs.Parse(args)

	k, m, vCount := 8, 2, 10
	if p, ok := storage.Profiles[*profile]; ok {
		k, m, vCount = p.DataShards, p.ParityShards, p.VolumeCount
	}
	if *dataShards > 0 {
		k = *dataShards
	}
	if *parityShards > 0 {
		m = *parityShards
	}
	if *volCount > 0 {
		vCount = *volCount
	} else if vCount < k+m {
		vCount = k + m
	}

	var paths []string
	if strings.TrimSpace(*volPaths) != "" {
		for _, p := range strings.Split(*volPaths, ",") {
			if t := strings.TrimSpace(p); t != "" {
				paths = append(paths, t)
			}
		}
	}

	eng, err := storage.InitPool(storage.InitOptions{
		RootDir:          *dir,
		PoolName:         *name,
		TargetCapacityGB: *capGB,
		ChunkSizeBytes:   *chunkMB * 1024 * 1024,
		DataShards:       k,
		ParityShards:     m,
		VolumeCount:      vCount,
		VolumePaths:      paths,
		Compression:      !*noComp,
		Encryption:       !*noEnc,
		RequireS3Auth:    *requireAuth,
		CreateDefaultBkt: true,
	})
	if err != nil {
		return err
	}
	defer eng.Close()

	cfg := eng.Config()
	st := eng.Stats()
	fmt.Printf("Initialized PetaVault software-defined pool %q at %s\n", cfg.PoolName, cfg.RootDir)
	fmt.Printf("  Target Usable Capacity : %d GB (%.2f PB)\n", st.TargetCapacityGB, float64(st.TargetCapacityGB)/1e6)
	fmt.Printf("  Raw Pool Quota         : %d GB across %d software volumes\n", st.RawCapacityGB, st.TotalVolumes)
	fmt.Printf("  Erasure Coding         : Reed-Solomon %d+%d (%.1f%% efficiency, tolerates %d simultaneous failures)\n", st.DataShards, st.ParityShards, st.StorageEfficiencyPct, st.FaultTolerance)
	fmt.Printf("  Data Pipeline          : %d MiB chunks | SHA-256 Dedup | Compression=%v | AES-256-GCM=%v\n", *chunkMB, cfg.Compression, cfg.Encryption)
	fmt.Printf("  S3 Access Key          : %s\n", cfg.AccessKey)
	fmt.Printf("  S3 Secret Key          : %s\n", cfg.SecretKey)
	fmt.Printf("\nNext step:\n  petavault serve --dir %s --addr :8080 --s3-addr :9000\n", *dir)
	return nil
}

func cmdServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	dir := fs.String("dir", "./vault-1pb", "Pool root directory")
	addr := fs.String("addr", ":8080", "Web Drive UI & REST API listen address")
	s3Addr := fs.String("s3-addr", ":9000", "S3-compatible Object API listen address (empty to disable dedicated port)")
	autoInit := fs.Bool("auto-init", true, "Automatically initialize a 1,000,000 GB software pool if --dir is not initialized")
	_ = fs.Parse(args)

	cfgPath := filepath.Join(*dir, "petavault.json")
	var eng *storage.Engine
	var err error
	if _, statErr := os.Stat(cfgPath); errors.Is(statErr, os.ErrNotExist) && *autoInit {
		fmt.Printf("No pool found at %s — auto-initializing 1,000,000 GB (1 PB) balanced RS(8+2) software pool...\n", *dir)
		eng, err = storage.InitPool(storage.InitOptions{
			RootDir:          *dir,
			PoolName:         "petavault-1pb",
			TargetCapacityGB: 1_000_000,
			ChunkSizeBytes:   storage.DefaultChunkSizeBytes,
			DataShards:       8,
			ParityShards:     2,
			VolumeCount:      10,
			Compression:      true,
			Encryption:       true,
			CreateDefaultBkt: true,
		})
	} else {
		eng, err = storage.OpenPool(*dir)
	}
	if err != nil {
		return err
	}
	defer eng.Close()

	srv := server.New(eng, *s3Addr)
	uiServer := &http.Server{Addr: *addr, Handler: srv}

	errCh := make(chan error, 2)
	go func() {
		fmt.Printf("PetaVault Web Drive & Ops UI listening on http://localhost%s\n", normalizeListen(*addr))
		if err := uiServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	var s3Server *http.Server
	if *s3Addr != "" {
		s3Server = &http.Server{Addr: *s3Addr, Handler: srv.S3Handler()}
		go func() {
			fmt.Printf("PetaVault S3-Compatible API listening on http://localhost%s\n", normalizeListen(*s3Addr))
			if err := s3Server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- err
			}
		}()
	}

	cfg := eng.Config()
	fmt.Printf("Pool: %s | Capacity: %d GB | RS %d+%d | S3 Access Key: %s\n", cfg.PoolName, cfg.TargetCapacityGB, cfg.DataShards, cfg.ParityShards, cfg.AccessKey)

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	select {
	case err := <-errCh:
		return err
	case sig := <-sigCh:
		fmt.Printf("\nReceived %v — flushing catalog snapshot and shutting down...\n", sig)
		_ = uiServer.Close()
		if s3Server != nil {
			_ = s3Server.Close()
		}
		return nil
	}
}

func normalizeListen(addr string) string {
	if strings.HasPrefix(addr, ":") {
		return addr
	}
	if idx := strings.LastIndex(addr, ":"); idx >= 0 {
		return addr[idx:]
	}
	return ":" + addr
}

func cmdStatus(args []string) error {
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	dir := fs.String("dir", "./vault-1pb", "Pool root directory")
	asJSON := fs.Bool("json", false, "Output raw JSON")
	_ = fs.Parse(args)

	eng, err := storage.OpenPool(*dir)
	if err != nil {
		return err
	}
	defer eng.Close()

	st := eng.Stats()
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(st)
	}

	fmt.Printf("PetaVault Pool: %s [%s]\n", st.PoolName, strings.ToUpper(st.PoolHealth))
	fmt.Printf("  Target Usable Capacity : %d GB (%.2f PB)\n", st.TargetCapacityGB, float64(st.TargetCapacityGB)/1e6)
	fmt.Printf("  Raw Pool Quota         : %d GB (%d/%d volumes online)\n", st.RawCapacityGB, st.OnlineVolumes, st.TotalVolumes)
	fmt.Printf("  Erasure Coding         : RS %d+%d (%.1f%% efficiency, fault tolerance = %d)\n", st.DataShards, st.ParityShards, st.StorageEfficiencyPct, st.FaultTolerance)
	fmt.Printf("  Logical Stored         : %d bytes (%d objects in %d buckets)\n", st.LogicalBytes, st.ObjectCount, st.BucketCount)
	fmt.Printf("  Physical Shards        : %d bytes (%d unique chunks)\n", st.PhysicalShardBytes, st.ChunkCount)
	fmt.Printf("  Efficiency             : Dedup %.2fx (saved %d bytes) | Compression %.2fx\n", st.DedupRatio, st.DedupSavedBytes, st.CompressionRatio)
	fmt.Println("\nVolumes:")
	for _, v := range st.Volumes {
		fmt.Printf("  %-8s %-8s quota=%7d GB  used=%10d B  shards=%5d  path=%s\n", v.ID, v.Status, v.QuotaGB, v.PhysicalUsedBytes, v.ShardCount, v.Path)
	}
	return nil
}

func cmdPool(args []string) error {
	if len(args) < 1 {
		return errors.New("usage: petavault pool <add-volume|offline|online|bitrot> [flags]")
	}
	sub := args[0]
	fs := flag.NewFlagSet("pool "+sub, flag.ExitOnError)
	dir := fs.String("dir", "./vault-1pb", "Pool root directory")
	path := fs.String("path", "", "Filesystem path for new volume")
	quotaGB := fs.Uint64("quota-gb", 125_000, "Volume logical quota in GB")
	tier := fs.String("tier", "software", "Storage tier label (software, nvme, hdd, archive)")
	_ = fs.Parse(args[1:])

	eng, err := storage.OpenPool(*dir)
	if err != nil {
		return err
	}
	defer eng.Close()

	switch sub {
	case "add-volume":
		vol, err := eng.AddVolume(*path, *quotaGB, *tier)
		if err != nil {
			return err
		}
		fmt.Printf("Added volume %s (%d GB quota, tier=%s) at %s\n", vol.ID, vol.QuotaGB, vol.Tier, vol.Path)
		return nil
	case "offline", "online":
		if fs.NArg() < 1 {
			return fmt.Errorf("usage: petavault pool %s [--dir DIR] <volume-id>", sub)
		}
		volID := fs.Arg(0)
		if err := eng.SetVolumeStatus(volID, sub); err != nil {
			return err
		}
		fmt.Printf("Volume %s is now %s\n", volID, sub)
		return nil
	case "bitrot":
		if fs.NArg() < 1 {
			return errors.New("usage: petavault pool bitrot [--dir DIR] <volume-id>")
		}
		msg, err := eng.SimulateBitRot(fs.Arg(0))
		if err != nil {
			return err
		}
		fmt.Println(msg)
		return nil
	default:
		return fmt.Errorf("unknown pool subcommand %q", sub)
	}
}

func cmdBucket(args []string) error {
	if len(args) < 1 {
		return errors.New("usage: petavault bucket <ls|create|rm> [flags]")
	}
	sub := args[0]
	fs := flag.NewFlagSet("bucket "+sub, flag.ExitOnError)
	dir := fs.String("dir", "./vault-1pb", "Pool root directory")
	force := fs.Bool("force", false, "Force delete non-empty bucket")
	_ = fs.Parse(args[1:])

	eng, err := storage.OpenPool(*dir)
	if err != nil {
		return err
	}
	defer eng.Close()

	switch sub {
	case "ls":
		for _, b := range eng.ListBuckets() {
			fmt.Printf("%-24s objects=%-6d bytes=%-12d created=%s\n", b.Name, b.ObjectCount, b.LogicalBytes, b.CreatedAt.Format(time.RFC3339))
		}
	case "create":
		if fs.NArg() < 1 {
			return errors.New("bucket name required")
		}
		b, err := eng.CreateBucket(fs.Arg(0))
		if err != nil {
			return err
		}
		fmt.Printf("Created bucket %q\n", b.Name)
	case "rm":
		if fs.NArg() < 1 {
			return errors.New("bucket name required")
		}
		if err := eng.DeleteBucket(fs.Arg(0), *force); err != nil {
			return err
		}
		fmt.Printf("Deleted bucket %q\n", fs.Arg(0))
	default:
		return fmt.Errorf("unknown bucket subcommand %q", sub)
	}
	return nil
}

func cmdListObjects(args []string) error {
	fs := flag.NewFlagSet("ls", flag.ExitOnError)
	dir := fs.String("dir", "./vault-1pb", "Pool root directory")
	prefix := fs.String("prefix", "", "Key prefix filter")
	_ = fs.Parse(args)
	if fs.NArg() < 1 {
		return errors.New("usage: petavault ls [--dir DIR] <bucket>")
	}
	eng, err := storage.OpenPool(*dir)
	if err != nil {
		return err
	}
	defer eng.Close()

	objs, _, err := eng.ListObjects(fs.Arg(0), *prefix, "", 10000)
	if err != nil {
		return err
	}
	for _, o := range objs {
		fmt.Printf("%12d  %s  chunks=%-3d  %s\n", o.Size, o.UpdatedAt.Format("2006-01-02 15:04"), len(o.Chunks), o.Key)
	}
	return nil
}

func cmdPutObject(args []string) error {
	fs := flag.NewFlagSet("put", flag.ExitOnError)
	dir := fs.String("dir", "./vault-1pb", "Pool root directory")
	_ = fs.Parse(args)
	if fs.NArg() < 2 {
		return errors.New("usage: petavault put [--dir DIR] <local-file> <bucket>/<key>")
	}
	localPath := fs.Arg(0)
	bucket, key, ok := strings.Cut(fs.Arg(1), "/")
	if !ok || bucket == "" || key == "" {
		return errors.New("destination must be <bucket>/<key>")
	}
	f, err := os.Open(localPath)
	if err != nil {
		return err
	}
	defer f.Close()

	eng, err := storage.OpenPool(*dir)
	if err != nil {
		return err
	}
	defer eng.Close()

	obj, err := eng.PutObject(bucket, key, "", f, nil)
	if err != nil {
		return err
	}
	fmt.Printf("Uploaded %s -> %s/%s (%d bytes, %d chunks, etag=%s)\n", localPath, obj.Bucket, obj.Key, obj.Size, len(obj.Chunks), obj.ETag)
	return nil
}

func cmdGetObject(args []string) error {
	fs := flag.NewFlagSet("get", flag.ExitOnError)
	dir := fs.String("dir", "./vault-1pb", "Pool root directory")
	_ = fs.Parse(args)
	if fs.NArg() < 2 {
		return errors.New("usage: petavault get [--dir DIR] <bucket>/<key> <local-file>")
	}
	bucket, key, ok := strings.Cut(fs.Arg(0), "/")
	if !ok || bucket == "" || key == "" {
		return errors.New("source must be <bucket>/<key>")
	}
	outPath := fs.Arg(1)

	eng, err := storage.OpenPool(*dir)
	if err != nil {
		return err
	}
	defer eng.Close()

	var out io.Writer
	if outPath == "-" {
		out = os.Stdout
	} else {
		f, err := os.Create(outPath)
		if err != nil {
			return err
		}
		defer f.Close()
		out = f
	}
	obj, err := eng.GetObject(bucket, key, out)
	if err != nil {
		return err
	}
	if outPath != "-" {
		fmt.Printf("Downloaded %s/%s -> %s (%d bytes)\n", obj.Bucket, obj.Key, outPath, obj.Size)
	}
	return nil
}

func cmdDeleteObject(args []string) error {
	fs := flag.NewFlagSet("rm", flag.ExitOnError)
	dir := fs.String("dir", "./vault-1pb", "Pool root directory")
	_ = fs.Parse(args)
	if fs.NArg() < 1 {
		return errors.New("usage: petavault rm [--dir DIR] <bucket>/<key>")
	}
	bucket, key, ok := strings.Cut(fs.Arg(0), "/")
	if !ok {
		return errors.New("target must be <bucket>/<key>")
	}
	eng, err := storage.OpenPool(*dir)
	if err != nil {
		return err
	}
	defer eng.Close()
	if err := eng.DeleteObject(bucket, key); err != nil {
		return err
	}
	fmt.Printf("Deleted %s/%s\n", bucket, key)
	return nil
}

func cmdScrub(args []string) error {
	fs := flag.NewFlagSet("scrub", flag.ExitOnError)
	dir := fs.String("dir", "./vault-1pb", "Pool root directory")
	_ = fs.Parse(args)
	eng, err := storage.OpenPool(*dir)
	if err != nil {
		return err
	}
	defer eng.Close()

	rep, err := eng.Scrub()
	if err != nil {
		return err
	}
	fmt.Printf("Scrub completed in %d ms | Healthy=%v\n", rep.DurationMs, rep.Healthy)
	fmt.Printf("  Chunks Scanned   : %d\n", rep.ChunksScanned)
	fmt.Printf("  Shards Verified  : %d\n", rep.ShardsVerified)
	fmt.Printf("  Corrupted Shards : %d\n", rep.CorruptedShards)
	fmt.Printf("  Missing Shards   : %d\n", rep.MissingShards)
	fmt.Printf("  Offline Shards   : %d\n", rep.OfflineShards)
	fmt.Printf("  Unrecoverable    : %d\n", rep.Unrecoverable)
	for _, iss := range rep.Issues {
		fmt.Printf("  [ISSUE] chunk=%s shard=%d volume=%s reason=%s\n", iss.ChunkID[:12], iss.ShardIndex, iss.VolumeID, iss.Reason)
	}
	return nil
}

func cmdHeal(args []string) error {
	fs := flag.NewFlagSet("heal", flag.ExitOnError)
	dir := fs.String("dir", "./vault-1pb", "Pool root directory")
	_ = fs.Parse(args)
	eng, err := storage.OpenPool(*dir)
	if err != nil {
		return err
	}
	defer eng.Close()

	rep, err := eng.Heal()
	if err != nil {
		return err
	}
	fmt.Printf("Heal completed in %d ms\n", rep.DurationMs)
	fmt.Printf("  Chunks Inspected : %d\n", rep.ChunksInspected)
	fmt.Printf("  Chunks Healed    : %d\n", rep.ChunksHealed)
	fmt.Printf("  Shards Rebuilt   : %d\n", rep.ShardsRebuilt)
	fmt.Printf("  Shards Relocated : %d\n", rep.ShardsRelocated)
	fmt.Printf("  Unrecoverable    : %d\n", rep.UnrecoverableCount)
	for _, e := range rep.Errors {
		fmt.Printf("  [NOTE] %s\n", e)
	}
	return nil
}

func cmdPlan(args []string) error {
	fs := flag.NewFlagSet("plan", flag.ExitOnError)
	capGB := fs.Uint64("capacity-gb", 1_000_000, "Target usable capacity in GB")
	k := fs.Int("data-shards", 8, "Reed-Solomon data shards K")
	m := fs.Int("parity-shards", 2, "Reed-Solomon parity shards M")
	driveGB := fs.Uint64("drive-gb", 0, "Optional drive/volume size in GB (0 = software virtual)")
	dedup := fs.Float64("dedup", 1.35, "Expected deduplication ratio")
	comp := fs.Float64("comp", 1.25, "Expected compression ratio")
	chunkMB := fs.Int("chunk-mb", 4, "Chunk size in MiB")
	asJSON := fs.Bool("json", false, "Output JSON")
	_ = fs.Parse(args)

	plan := provision.BuildPlan(provision.PlanInput{
		TargetUsableGB:     *capGB,
		DataShards:         *k,
		ParityShards:       *m,
		DriveSizeGB:        *driveGB,
		ExpectedDedupRatio: *dedup,
		ExpectedCompRatio:  *comp,
		ChunkSizeMB:        *chunkMB,
	})

	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(plan)
	}

	fmt.Printf("PetaVault Software-Defined Architecture Plan (%s)\n", plan.RecommendedProfile)
	fmt.Printf("  Target Usable Capacity     : %d GB (%.2f PB)\n", plan.TargetUsableGB, plan.TargetUsablePB)
	fmt.Printf("  Effective Logical Capacity : %d GB (%.2f PB) [%.2fx dedup * %.2fx comp]\n", plan.EffectiveLogicalGB, plan.EffectiveLogicalPB, *dedup, *comp)
	fmt.Printf("  Raw Capacity Required      : %d GB (%.2f PB) [%.1f%% RS efficiency]\n", plan.RawRequiredGB, plan.RawRequiredPB, plan.StorageEfficiencyPct)
	fmt.Printf("  Erasure Coding             : RS %d+%d (tolerates %d simultaneous failures)\n", *k, *m, plan.FaultTolerance)
	fmt.Printf("  Software Volumes           : %d volumes x %d GB quota\n", plan.RecommendedVolumes, plan.PerVolumeQuotaGB)
	fmt.Printf("  Estimated Durability       : %s\n", plan.DurabilityEstimate)
	fmt.Printf("  Metadata Index Footprint   : ~%.2f GB RAM / ~%.2f GB catalog disk\n", plan.EstimatedMetadataRAMGB, plan.EstimatedCatalogDiskGB)
	fmt.Printf("  Estimated Single Rebuild   : ~%.1f hours @ 200 MB/s\n", plan.EstimatedRebuildHours)
	fmt.Println("\nRecommendations:")
	for _, note := range plan.Notes {
		fmt.Printf("  - %s\n", note)
	}
	return nil
}

func cmdProvision(args []string) error {
	fs := flag.NewFlagSet("provision", flag.ExitOnError)
	outDir := fs.String("out", "./deploy-1pb", "Output directory for deployment bundle")
	capGB := fs.Uint64("capacity-gb", 1_000_000, "Target usable capacity in GB")
	k := fs.Int("data-shards", 8, "Reed-Solomon data shards K")
	m := fs.Int("parity-shards", 2, "Reed-Solomon parity shards M")
	driveGB := fs.Uint64("drive-gb", 0, "Optional drive/volume size in GB")
	chunkMB := fs.Int("chunk-mb", 4, "Chunk size in MiB")
	_ = fs.Parse(args)

	files, err := provision.GenerateBundle(*outDir, provision.PlanInput{
		TargetUsableGB:     *capGB,
		DataShards:         *k,
		ParityShards:       *m,
		DriveSizeGB:        *driveGB,
		ExpectedDedupRatio: 1.35,
		ExpectedCompRatio:  1.25,
		ChunkSizeMB:        *chunkMB,
	})
	if err != nil {
		return err
	}
	fmt.Printf("Generated PetaVault 1 PB software-defined deployment bundle in %s:\n", *outDir)
	for _, f := range files {
		fmt.Printf("  - %s\n", f)
	}
	return nil
}

func cmdBench(args []string) error {
	fs := flag.NewFlagSet("bench", flag.ExitOnError)
	sizeMB := fs.Int("size-mb", 32, "Payload size in MiB to benchmark")
	k := fs.Int("data-shards", 8, "Reed-Solomon data shards K")
	m := fs.Int("parity-shards", 2, "Reed-Solomon parity shards M")
	_ = fs.Parse(args)

	codec, err := erasure.NewCodec(*k, *m)
	if err != nil {
		return err
	}
	payload := make([]byte, *sizeMB*1024*1024)
	_, _ = rand.Read(payload)
	key := make([]byte, 32)
	_, _ = rand.Read(key)

	t0 := time.Now()
	enc, err := storage.Encrypt(key, payload)
	if err != nil {
		return err
	}
	encDur := time.Since(t0)

	t1 := time.Now()
	shards, err := codec.Encode(enc)
	if err != nil {
		return err
	}
	rsEncDur := time.Since(t1)

	// Simulate losing M data shards and time full Reed-Solomon reconstruction.
	for i := 0; i < *m && i < *k; i++ {
		shards[i] = nil
	}
	t2 := time.Now()
	if err := codec.Reconstruct(shards); err != nil {
		return err
	}
	rsRecDur := time.Since(t2)

	mb := float64(*sizeMB)
	fmt.Printf("PetaVault Software Pipeline Benchmark (%d MiB payload, RS %d+%d):\n", *sizeMB, *k, *m)
	fmt.Printf("  AES-256-GCM Encrypt       : %7.1f MiB/s (%v)\n", mb/encDur.Seconds(), encDur.Round(time.Millisecond))
	fmt.Printf("  Reed-Solomon Encode       : %7.1f MiB/s (%v)\n", mb/rsEncDur.Seconds(), rsEncDur.Round(time.Millisecond))
	fmt.Printf("  Reed-Solomon Reconstruct  : %7.1f MiB/s (%v, %d shards lost)\n", mb/rsRecDur.Seconds(), rsRecDur.Round(time.Millisecond), *m)
	return nil
}
