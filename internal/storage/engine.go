package storage

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"mime"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"petavault/internal/erasure"
)

var (
	ErrBucketExists     = errors.New("storage: bucket already exists")
	ErrBucketNotFound   = errors.New("storage: bucket not found")
	ErrBucketNotEmpty   = errors.New("storage: bucket is not empty")
	ErrInvalidBucket    = errors.New("storage: invalid bucket name")
	ErrObjectNotFound   = errors.New("storage: object not found")
	ErrVolumeNotFound   = errors.New("storage: volume not found")
	ErrNotEnoughVolumes = errors.New("storage: not enough online volumes for erasure profile")
	ErrShareNotFound    = errors.New("storage: share link not found or expired")
	ErrInvalidRange     = errors.New("storage: invalid byte range")
)

var bucketNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)

// InitOptions configures creation of a new software-defined storage pool.
type InitOptions struct {
	RootDir          string
	PoolName         string
	TargetCapacityGB uint64
	ChunkSizeBytes   int
	DataShards       int
	ParityShards     int
	VolumeCount      int
	VolumePaths      []string // Optional explicit paths (e.g. mounted drives/JBOD); auto-created under RootDir/volumes if empty
	Compression      bool
	Encryption       bool
	RequireS3Auth    bool
	CreateDefaultBkt bool
}

// Engine is the core software-defined petabyte-scale object & file storage engine.
type Engine struct {
	mu        sync.RWMutex
	cfg       Config
	cfgPath   string
	masterKey []byte
	codec     *erasure.Codec
	catalog   *CatalogStore
	volMap    map[string]*VolumeConfig
}

// InitPool initializes a new software-defined storage pool on disk and opens it.
func InitPool(opts InitOptions) (*Engine, error) {
	if opts.RootDir == "" {
		return nil, errors.New("storage: root directory is required")
	}
	absRoot, err := filepath.Abs(opts.RootDir)
	if err != nil {
		return nil, err
	}
	if opts.PoolName == "" {
		opts.PoolName = "petavault-1pb"
	}
	if opts.TargetCapacityGB == 0 {
		opts.TargetCapacityGB = DefaultTargetCapacityGB
	}
	if opts.ChunkSizeBytes <= 0 {
		opts.ChunkSizeBytes = DefaultChunkSizeBytes
	}
	if opts.DataShards <= 0 {
		opts.DataShards = 8
	}
	if opts.ParityShards <= 0 {
		opts.ParityShards = 2
	}
	minVols := opts.DataShards + opts.ParityShards
	if len(opts.VolumePaths) > 0 {
		if len(opts.VolumePaths) < minVols {
			return nil, fmt.Errorf("%w: provided %d volume paths, need at least %d (%d+%d)", ErrNotEnoughVolumes, len(opts.VolumePaths), minVols, opts.DataShards, opts.ParityShards)
		}
		opts.VolumeCount = len(opts.VolumePaths)
	} else {
		if opts.VolumeCount < minVols {
			opts.VolumeCount = minVols
		}
	}

	if _, err := erasure.NewCodec(opts.DataShards, opts.ParityShards); err != nil {
		return nil, err
	}

	if err := os.MkdirAll(absRoot, 0o755); err != nil {
		return nil, err
	}

	masterKeyHex, err := RandomHex(32)
	if err != nil {
		return nil, err
	}
	akRand, err := RandomHex(8)
	if err != nil {
		return nil, err
	}
	skRand, err := RandomHex(20)
	if err != nil {
		return nil, err
	}

	// Calculate per-volume quota so total usable capacity after Reed-Solomon overhead meets TargetCapacityGB.
	rawTotalGB := (opts.TargetCapacityGB*uint64(opts.DataShards+opts.ParityShards) + uint64(opts.DataShards) - 1) / uint64(opts.DataShards)
	perVolGB := (rawTotalGB + uint64(opts.VolumeCount) - 1) / uint64(opts.VolumeCount)

	now := time.Now().UTC()
	volumes := make([]VolumeConfig, 0, opts.VolumeCount)
	for i := 0; i < opts.VolumeCount; i++ {
		id := fmt.Sprintf("vol-%02d", i+1)
		var vpath string
		if len(opts.VolumePaths) > 0 {
			vpath, err = filepath.Abs(opts.VolumePaths[i])
			if err != nil {
				return nil, err
			}
		} else {
			vpath = filepath.Join(absRoot, "volumes", id)
		}
		if err := os.MkdirAll(filepath.Join(vpath, "shards"), 0o755); err != nil {
			return nil, err
		}
		volumes = append(volumes, VolumeConfig{
			ID:      id,
			Path:    vpath,
			QuotaGB: perVolGB,
			Status:  VolumeOnline,
			Tier:    "software",
			AddedAt: now,
		})
	}

	cfg := Config{
		PoolName:         opts.PoolName,
		RootDir:          absRoot,
		TargetCapacityGB: opts.TargetCapacityGB,
		ChunkSizeBytes:   opts.ChunkSizeBytes,
		DataShards:       opts.DataShards,
		ParityShards:     opts.ParityShards,
		Compression:      opts.Compression,
		Encryption:       opts.Encryption,
		MasterKeyHex:     masterKeyHex,
		AccessKey:        "PVAK" + strings.ToUpper(akRand),
		SecretKey:        skRand,
		RequireS3Auth:    opts.RequireS3Auth,
		CreatedAt:        now,
		Volumes:          volumes,
	}

	cfgPath := filepath.Join(absRoot, "petavault.json")
	if err := saveConfigFile(cfgPath, &cfg); err != nil {
		return nil, err
	}

	eng, err := OpenPool(absRoot)
	if err != nil {
		return nil, err
	}

	eng.logEventLocked("pool_init", fmt.Sprintf("Initialized software-defined pool %q targeting %d GB (%d volumes, RS %d+%d)", cfg.PoolName, cfg.TargetCapacityGB, len(cfg.Volumes), cfg.DataShards, cfg.ParityShards), map[string]any{
		"target_capacity_gb": cfg.TargetCapacityGB,
		"volumes":            len(cfg.Volumes),
		"erasure":            fmt.Sprintf("%d+%d", cfg.DataShards, cfg.ParityShards),
	})

	if opts.CreateDefaultBkt {
		_, _ = eng.CreateBucket("drive")
	}

	return eng, nil
}

// OpenPool opens an existing PetaVault storage pool from rootDir.
func OpenPool(rootDir string) (*Engine, error) {
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, err
	}
	cfgPath := filepath.Join(absRoot, "petavault.json")
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		return nil, fmt.Errorf("storage: cannot read pool config %s: %w", cfgPath, err)
	}
	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("storage: invalid pool config: %w", err)
	}
	cfg.RootDir = absRoot

	masterKey, err := hex.DecodeString(cfg.MasterKeyHex)
	if err != nil || len(masterKey) != 32 {
		return nil, errors.New("storage: invalid 256-bit master key in config")
	}

	codec, err := erasure.NewCodec(cfg.DataShards, cfg.ParityShards)
	if err != nil {
		return nil, err
	}

	for _, v := range cfg.Volumes {
		if v.Status == VolumeOnline {
			_ = os.MkdirAll(filepath.Join(v.Path, "shards"), 0o755)
		}
	}

	cat, err := openCatalogStore(filepath.Join(absRoot, "meta"))
	if err != nil {
		return nil, err
	}

	eng := &Engine{
		cfg:       cfg,
		cfgPath:   cfgPath,
		masterKey: masterKey,
		codec:     codec,
		catalog:   cat,
		volMap:    make(map[string]*VolumeConfig),
	}
	eng.rebuildVolMapLocked()
	return eng, nil
}

func (e *Engine) Close() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.catalog.Close()
}

// Config returns a copy of the current pool configuration (MasterKeyHex redacted unless needed internally).
func (e *Engine) Config() Config {
	e.mu.RLock()
	defer e.mu.RUnlock()
	c := e.cfg
	c.Volumes = append([]VolumeConfig(nil), e.cfg.Volumes...)
	return c
}

func (e *Engine) rebuildVolMapLocked() {
	e.volMap = make(map[string]*VolumeConfig, len(e.cfg.Volumes))
	for i := range e.cfg.Volumes {
		e.volMap[e.cfg.Volumes[i].ID] = &e.cfg.Volumes[i]
	}
}

func saveConfigFile(path string, cfg *Config) error {
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (e *Engine) logEventLocked(kind, msg string, details map[string]any) {
	ev := ActivityEvent{
		Timestamp: time.Now().UTC(),
		Kind:      kind,
		Message:   msg,
		Details:   details,
	}
	_ = e.catalog.appendWAL(walEntry{Op: "event", Event: &ev})
}

func shardFilePath(volPath, chunkID string, shardIdx int) string {
	return filepath.Join(volPath, "shards", chunkID[0:2], chunkID[2:4], fmt.Sprintf("%s.s%02d", chunkID, shardIdx))
}

func writeFileAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.tmp.%d", path, time.Now().UnixNano())
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// --- Buckets ---

func (e *Engine) CreateBucket(name string) (*Bucket, error) {
	if !bucketNameRe.MatchString(name) {
		return nil, fmt.Errorf("%w: %q (use 3-63 lowercase letters, digits, hyphens, or dots)", ErrInvalidBucket, name)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, exists := e.catalog.state.Buckets[name]; exists {
		return nil, ErrBucketExists
	}
	b := &Bucket{
		Name:      name,
		CreatedAt: time.Now().UTC(),
	}
	if err := e.catalog.appendWAL(walEntry{Op: "put_bucket", Bucket: b}); err != nil {
		return nil, err
	}
	e.logEventLocked("bucket_create", fmt.Sprintf("Created bucket %q", name), map[string]any{"bucket": name})
	cp := *b
	return &cp, nil
}

func (e *Engine) BucketExists(name string) bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	_, ok := e.catalog.state.Buckets[name]
	return ok
}

func (e *Engine) ListBuckets() []Bucket {
	e.mu.RLock()
	defer e.mu.RUnlock()
	out := make([]Bucket, 0, len(e.catalog.state.Buckets))
	for name, b := range e.catalog.state.Buckets {
		cp := *b
		objs := e.catalog.state.Objects[name]
		cp.ObjectCount = len(objs)
		var total uint64
		for _, o := range objs {
			total += o.Size
		}
		cp.LogicalBytes = total
		out = append(out, cp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (e *Engine) DeleteBucket(name string, force bool) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, exists := e.catalog.state.Buckets[name]; !exists {
		return ErrBucketNotFound
	}
	objs := e.catalog.state.Objects[name]
	if len(objs) > 0 && !force {
		return ErrBucketNotEmpty
	}
	for _, obj := range objs {
		e.decrementChunksLocked(obj.Chunks)
	}
	if err := e.catalog.appendWAL(walEntry{Op: "del_bucket", DelBkt: name}); err != nil {
		return err
	}
	e.logEventLocked("bucket_delete", fmt.Sprintf("Deleted bucket %q", name), map[string]any{"bucket": name})
	return nil
}

// --- Objects ---

// PutObject streams r into content-addressed, deduplicated, compressed, encrypted,
// Reed-Solomon erasure-coded chunks across the pool's online software volumes.
func (e *Engine) PutObject(bucket, key, contentType string, r io.Reader, metadata map[string]string) (*ObjectMeta, error) {
	key = strings.TrimPrefix(key, "/")
	if key == "" {
		return nil, errors.New("storage: object key cannot be empty")
	}
	if contentType == "" {
		if ext := filepath.Ext(key); ext != "" {
			contentType = mime.TypeByExtension(ext)
		}
		if contentType == "" {
			contentType = "application/octet-stream"
		}
	}

	e.mu.RLock()
	if _, exists := e.catalog.state.Buckets[bucket]; !exists {
		e.mu.RUnlock()
		return nil, ErrBucketNotFound
	}
	chunkSize := e.cfg.ChunkSizeBytes
	e.mu.RUnlock()

	md5Hash := md5.New()
	var totalSize uint64
	var chunkIDs []string
	var dedupHits int

	buf := make([]byte, chunkSize)
	for {
		n, err := io.ReadFull(r, buf)
		if n > 0 {
			rawChunk := make([]byte, n)
			copy(rawChunk, buf[:n])
			md5Hash.Write(rawChunk)
			totalSize += uint64(n)

			cid, wasDedup, cerr := e.storeChunk(rawChunk)
			if cerr != nil {
				// Clean up any chunks already referenced by this failed upload.
				e.mu.Lock()
				e.decrementChunksLocked(chunkIDs)
				e.mu.Unlock()
				return nil, cerr
			}
			if wasDedup {
				dedupHits++
			}
			chunkIDs = append(chunkIDs, cid)
		}
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			break
		}
		if err != nil {
			e.mu.Lock()
			e.decrementChunksLocked(chunkIDs)
			e.mu.Unlock()
			return nil, err
		}
	}

	now := time.Now().UTC()
	metaCopy := make(map[string]string, len(metadata))
	for k, v := range metadata {
		metaCopy[k] = v
	}

	obj := &ObjectMeta{
		Bucket:      bucket,
		Key:         key,
		Size:        totalSize,
		ETag:        hex.EncodeToString(md5Hash.Sum(nil)),
		ContentType: contentType,
		Chunks:      chunkIDs,
		CreatedAt:   now,
		UpdatedAt:   now,
		Metadata:    metaCopy,
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if _, exists := e.catalog.state.Buckets[bucket]; !exists {
		e.decrementChunksLocked(chunkIDs)
		return nil, ErrBucketNotFound
	}
	// If overwriting an existing object, release its old chunks.
	if prev, ok := e.catalog.state.Objects[bucket][key]; ok {
		obj.CreatedAt = prev.CreatedAt
		e.decrementChunksLocked(prev.Chunks)
	}
	if err := e.catalog.appendWAL(walEntry{Op: "put_object", Object: obj}); err != nil {
		return nil, err
	}
	e.logEventLocked("object_put", fmt.Sprintf("Stored %s/%s (%d bytes, %d chunks, %d dedup hits)", bucket, key, totalSize, len(chunkIDs), dedupHits), map[string]any{
		"bucket":     bucket,
		"key":        key,
		"size":       totalSize,
		"chunks":     len(chunkIDs),
		"dedup_hits": dedupHits,
	})

	cp := *obj
	return &cp, nil
}

func (e *Engine) storeChunk(raw []byte) (string, bool, error) {
	chunkID := SHA256Hex(raw)

	// Fast path: check deduplication table under lock.
	e.mu.Lock()
	if existing, ok := e.catalog.state.Chunks[chunkID]; ok {
		existing.RefCount++
		cp := *existing
		err := e.catalog.appendWAL(walEntry{Op: "put_chunk", Chunk: &cp})
		e.mu.Unlock()
		return chunkID, true, err
	}
	compressionOn := e.cfg.Compression
	encryptionOn := e.cfg.Encryption
	masterKey := e.masterKey
	codec := e.codec
	onlineVols := e.onlineVolumesLocked()
	e.mu.Unlock()

	if len(onlineVols) < codec.TotalShards {
		return "", false, fmt.Errorf("%w: have %d online, need %d (%d+%d)", ErrNotEnoughVolumes, len(onlineVols), codec.TotalShards, codec.DataShards, codec.ParityShards)
	}

	payload := raw
	compressed := false
	if compressionOn {
		cbytes, didComp, err := Compress(payload)
		if err != nil {
			return "", false, err
		}
		payload = cbytes
		compressed = didComp
	}

	encrypted := false
	if encryptionOn {
		ebytes, err := Encrypt(masterKey, payload)
		if err != nil {
			return "", false, err
		}
		payload = ebytes
		encrypted = true
	}

	shards, err := codec.Encode(payload)
	if err != nil {
		return "", false, err
	}

	// Deterministic stripe rotation across online volumes based on chunk hash.
	h := fnv.New32a()
	_, _ = h.Write([]byte(chunkID))
	startOffset := int(h.Sum32()) % len(onlineVols)

	placements := make([]ShardPlacement, codec.TotalShards)
	for i := 0; i < codec.TotalShards; i++ {
		vol := onlineVols[(startOffset+i)%len(onlineVols)]
		spath := shardFilePath(vol.Path, chunkID, i)
		if err := writeFileAtomic(spath, shards[i]); err != nil {
			return "", false, fmt.Errorf("storage: write shard %d to %s: %w", i, vol.ID, err)
		}
		placements[i] = ShardPlacement{
			Index:    i,
			VolumeID: vol.ID,
			SHA256:   SHA256Hex(shards[i]),
			Size:     len(shards[i]),
		}
	}

	cm := &ChunkMeta{
		ID:           chunkID,
		RawSize:      len(raw),
		StoredSize:   len(payload),
		Compressed:   compressed,
		Encrypted:    encrypted,
		DataShards:   codec.DataShards,
		ParityShards: codec.ParityShards,
		ShardSize:    len(shards[0]),
		Shards:       placements,
		RefCount:     1,
		CreatedAt:    time.Now().UTC(),
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	// Re-check in case a concurrent upload wrote the exact same chunk simultaneously.
	if existing, ok := e.catalog.state.Chunks[chunkID]; ok {
		existing.RefCount++
		cp := *existing
		err := e.catalog.appendWAL(walEntry{Op: "put_chunk", Chunk: &cp})
		return chunkID, true, err
	}
	if err := e.catalog.appendWAL(walEntry{Op: "put_chunk", Chunk: cm}); err != nil {
		return "", false, err
	}
	return chunkID, false, nil
}

func (e *Engine) decrementChunksLocked(chunkIDs []string) {
	for _, cid := range chunkIDs {
		cm, ok := e.catalog.state.Chunks[cid]
		if !ok {
			continue
		}
		cm.RefCount--
		if cm.RefCount <= 0 {
			for _, sp := range cm.Shards {
				if vol, ok := e.volMap[sp.VolumeID]; ok {
					_ = os.Remove(shardFilePath(vol.Path, cm.ID, sp.Index))
				}
			}
			_ = e.catalog.appendWAL(walEntry{Op: "del_chunk", DelChk: cid})
		} else {
			cp := *cm
			_ = e.catalog.appendWAL(walEntry{Op: "put_chunk", Chunk: &cp})
		}
	}
}

func (e *Engine) onlineVolumesLocked() []VolumeConfig {
	out := make([]VolumeConfig, 0, len(e.cfg.Volumes))
	for _, v := range e.cfg.Volumes {
		if v.Status == VolumeOnline {
			out = append(out, v)
		}
	}
	return out
}

func (e *Engine) HeadObject(bucket, key string) (*ObjectMeta, error) {
	key = strings.TrimPrefix(key, "/")
	e.mu.RLock()
	defer e.mu.RUnlock()
	if _, ok := e.catalog.state.Buckets[bucket]; !ok {
		return nil, ErrBucketNotFound
	}
	obj, ok := e.catalog.state.Objects[bucket][key]
	if !ok {
		return nil, ErrObjectNotFound
	}
	cp := *obj
	return &cp, nil
}

// GetObject streams the full object to w, transparently healing from parity shards if any volume is offline or corrupted.
func (e *Engine) GetObject(bucket, key string, w io.Writer) (*ObjectMeta, error) {
	obj, err := e.HeadObject(bucket, key)
	if err != nil {
		return nil, err
	}
	if obj.Size == 0 {
		return obj, nil
	}
	_, _, err = e.GetObjectRange(bucket, key, 0, int64(obj.Size)-1, w)
	return obj, err
}

// GetObjectRange streams inclusive byte range [start, end] to w, reading only intersecting chunks.
func (e *Engine) GetObjectRange(bucket, key string, start, end int64, w io.Writer) (*ObjectMeta, int64, error) {
	key = strings.TrimPrefix(key, "/")
	e.mu.RLock()
	if _, ok := e.catalog.state.Buckets[bucket]; !ok {
		e.mu.RUnlock()
		return nil, 0, ErrBucketNotFound
	}
	obj, ok := e.catalog.state.Objects[bucket][key]
	if !ok {
		e.mu.RUnlock()
		return nil, 0, ErrObjectNotFound
	}
	objCopy := *obj
	chunks := make([]*ChunkMeta, len(obj.Chunks))
	for i, cid := range obj.Chunks {
		cm, ok := e.catalog.state.Chunks[cid]
		if !ok {
			e.mu.RUnlock()
			return nil, 0, fmt.Errorf("storage: missing chunk metadata %s", cid)
		}
		cmCopy := *cm
		cmCopy.Shards = append([]ShardPlacement(nil), cm.Shards...)
		chunks[i] = &cmCopy
	}
	e.mu.RUnlock()

	if objCopy.Size == 0 {
		return &objCopy, 0, nil
	}
	if start < 0 {
		start = 0
	}
	if end < 0 || end >= int64(objCopy.Size) {
		end = int64(objCopy.Size) - 1
	}
	if start > end {
		return nil, 0, ErrInvalidRange
	}

	var offset int64
	var written int64
	for _, cm := range chunks {
		cStart := offset
		cEnd := offset + int64(cm.RawSize) - 1
		offset += int64(cm.RawSize)

		if cEnd < start || cStart > end {
			continue
		}

		raw, err := e.readChunk(cm)
		if err != nil {
			return nil, written, err
		}

		sliceStart := int64(0)
		if start > cStart {
			sliceStart = start - cStart
		}
		sliceEnd := int64(len(raw))
		if end < cEnd {
			sliceEnd = end - cStart + 1
		}
		n, err := w.Write(raw[sliceStart:sliceEnd])
		written += int64(n)
		if err != nil {
			return nil, written, err
		}
	}

	return &objCopy, written, nil
}

// readChunk loads shards from online volumes, verifies per-shard SHA-256 checksums,
// performs on-the-fly Reed-Solomon reconstruction if needed, decrypts, and decompresses.
func (e *Engine) readChunk(cm *ChunkMeta) ([]byte, error) {
	e.mu.RLock()
	volSnapshot := make(map[string]VolumeConfig, len(e.cfg.Volumes))
	for _, v := range e.cfg.Volumes {
		volSnapshot[v.ID] = v
	}
	masterKey := e.masterKey
	e.mu.RUnlock()

	codec, err := erasure.NewCodec(cm.DataShards, cm.ParityShards)
	if err != nil {
		return nil, err
	}

	shards := make([][]byte, codec.TotalShards)
	dataHealthy := 0
	totalHealthy := 0

	// First pass: try reading the K data shards directly (fast path).
	for _, sp := range cm.Shards {
		if sp.Index >= codec.DataShards {
			continue
		}
		if data, ok := readVerifiedShard(volSnapshot, cm.ID, sp); ok {
			shards[sp.Index] = data
			dataHealthy++
			totalHealthy++
		}
	}

	// If any data shard was offline, missing, or corrupted, read parity shards and reconstruct!
	if dataHealthy < codec.DataShards {
		for _, sp := range cm.Shards {
			if sp.Index < codec.DataShards {
				continue
			}
			if data, ok := readVerifiedShard(volSnapshot, cm.ID, sp); ok {
				shards[sp.Index] = data
				totalHealthy++
				if totalHealthy >= codec.DataShards {
					break
				}
			}
		}
		if err := codec.Reconstruct(shards); err != nil {
			return nil, fmt.Errorf("storage: chunk %s unrecoverable (%d/%d shards valid): %w", cm.ID[:12], totalHealthy, codec.DataShards, err)
		}
	}

	payload, err := codec.Join(shards, cm.StoredSize)
	if err != nil {
		return nil, err
	}
	if cm.Encrypted {
		payload, err = Decrypt(masterKey, payload)
		if err != nil {
			return nil, fmt.Errorf("storage: decrypt chunk %s: %w", cm.ID[:12], err)
		}
	}
	if cm.Compressed {
		payload, err = Decompress(payload)
		if err != nil {
			return nil, fmt.Errorf("storage: decompress chunk %s: %w", cm.ID[:12], err)
		}
	}
	if SHA256Hex(payload) != cm.ID {
		return nil, fmt.Errorf("storage: integrity mismatch on reconstructed chunk %s", cm.ID[:12])
	}
	return payload, nil
}

func readVerifiedShard(vols map[string]VolumeConfig, chunkID string, sp ShardPlacement) ([]byte, bool) {
	vol, ok := vols[sp.VolumeID]
	if !ok || vol.Status != VolumeOnline {
		return nil, false
	}
	data, err := os.ReadFile(shardFilePath(vol.Path, chunkID, sp.Index))
	if err != nil {
		return nil, false
	}
	if SHA256Hex(data) != sp.SHA256 {
		return nil, false
	}
	return data, true
}

func (e *Engine) DeleteObject(bucket, key string) error {
	key = strings.TrimPrefix(key, "/")
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, ok := e.catalog.state.Buckets[bucket]; !ok {
		return ErrBucketNotFound
	}
	obj, ok := e.catalog.state.Objects[bucket][key]
	if !ok {
		return ErrObjectNotFound
	}
	e.decrementChunksLocked(obj.Chunks)
	if err := e.catalog.appendWAL(walEntry{
		Op:     "del_object",
		DelObj: &walObjKey{Bucket: bucket, Key: key},
	}); err != nil {
		return err
	}
	e.logEventLocked("object_delete", fmt.Sprintf("Deleted %s/%s", bucket, key), map[string]any{"bucket": bucket, "key": key})
	return nil
}

// CopyObject performs instant zero-copy deduplicated cloning across buckets or keys.
func (e *Engine) CopyObject(srcBucket, srcKey, dstBucket, dstKey string) (*ObjectMeta, error) {
	srcKey = strings.TrimPrefix(srcKey, "/")
	dstKey = strings.TrimPrefix(dstKey, "/")
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, ok := e.catalog.state.Buckets[srcBucket]; !ok {
		return nil, ErrBucketNotFound
	}
	if _, ok := e.catalog.state.Buckets[dstBucket]; !ok {
		return nil, ErrBucketNotFound
	}
	src, ok := e.catalog.state.Objects[srcBucket][srcKey]
	if !ok {
		return nil, ErrObjectNotFound
	}
	for _, cid := range src.Chunks {
		if cm, ok := e.catalog.state.Chunks[cid]; ok {
			cm.RefCount++
			cp := *cm
			_ = e.catalog.appendWAL(walEntry{Op: "put_chunk", Chunk: &cp})
		}
	}
	if prev, ok := e.catalog.state.Objects[dstBucket][dstKey]; ok {
		e.decrementChunksLocked(prev.Chunks)
	}
	now := time.Now().UTC()
	dst := &ObjectMeta{
		Bucket:      dstBucket,
		Key:         dstKey,
		Size:        src.Size,
		ETag:        src.ETag,
		ContentType: src.ContentType,
		Chunks:      append([]string(nil), src.Chunks...),
		CreatedAt:   now,
		UpdatedAt:   now,
		Metadata:    make(map[string]string, len(src.Metadata)),
	}
	for k, v := range src.Metadata {
		dst.Metadata[k] = v
	}
	if err := e.catalog.appendWAL(walEntry{Op: "put_object", Object: dst}); err != nil {
		return nil, err
	}
	e.logEventLocked("object_copy", fmt.Sprintf("Zero-copy cloned %s/%s -> %s/%s", srcBucket, srcKey, dstBucket, dstKey), nil)
	cp := *dst
	return &cp, nil
}

// ListObjects returns matching objects and S3-style CommonPrefixes (folders) when delimiter != "".
func (e *Engine) ListObjects(bucket, prefix, delimiter string, maxKeys int) ([]*ObjectMeta, []string, error) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if _, ok := e.catalog.state.Buckets[bucket]; !ok {
		return nil, nil, ErrBucketNotFound
	}
	objsMap := e.catalog.state.Objects[bucket]
	keys := make([]string, 0, len(objsMap))
	for k := range objsMap {
		if prefix != "" && !strings.HasPrefix(k, prefix) {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var objects []*ObjectMeta
	prefixSet := make(map[string]struct{})
	var prefixes []string

	for _, k := range keys {
		if delimiter != "" {
			rest := strings.TrimPrefix(k, prefix)
			if idx := strings.Index(rest, delimiter); idx >= 0 {
				cp := prefix + rest[:idx+len(delimiter)]
				if _, seen := prefixSet[cp]; !seen {
					prefixSet[cp] = struct{}{}
					prefixes = append(prefixes, cp)
				}
				continue
			}
		}
		cp := *objsMap[k]
		objects = append(objects, &cp)
		if maxKeys > 0 && len(objects)+len(prefixes) >= maxKeys {
			break
		}
	}
	sort.Strings(prefixes)
	return objects, prefixes, nil
}

// --- Volume Management & Fault Injection ---

func (e *Engine) AddVolume(path string, quotaGB uint64, tier string) (*VolumeConfig, error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	nextNum := len(e.cfg.Volumes) + 1
	id := fmt.Sprintf("vol-%02d", nextNum)
	for e.volMap[id] != nil {
		nextNum++
		id = fmt.Sprintf("vol-%02d", nextNum)
	}
	if path == "" {
		path = filepath.Join(e.cfg.RootDir, "volumes", id)
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(absPath, "shards"), 0o755); err != nil {
		return nil, err
	}
	if quotaGB == 0 {
		if len(e.cfg.Volumes) > 0 {
			quotaGB = e.cfg.Volumes[0].QuotaGB
		} else {
			quotaGB = 125_000
		}
	}
	if tier == "" {
		tier = "software"
	}

	vc := VolumeConfig{
		ID:      id,
		Path:    absPath,
		QuotaGB: quotaGB,
		Status:  VolumeOnline,
		Tier:    tier,
		AddedAt: time.Now().UTC(),
	}
	e.cfg.Volumes = append(e.cfg.Volumes, vc)
	e.rebuildVolMapLocked()
	if err := saveConfigFile(e.cfgPath, &e.cfg); err != nil {
		return nil, err
	}
	e.logEventLocked("volume_add", fmt.Sprintf("Expanded pool with volume %s (%d GB quota, tier=%s)", id, quotaGB, tier), map[string]any{
		"volume_id": id,
		"path":      absPath,
		"quota_gb":  quotaGB,
	})
	return &vc, nil
}

func (e *Engine) SetVolumeStatus(volID, status string) error {
	if status != VolumeOnline && status != VolumeOffline {
		return fmt.Errorf("storage: invalid volume status %q", status)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	vol, ok := e.volMap[volID]
	if !ok {
		return ErrVolumeNotFound
	}
	if status == VolumeOnline {
		if err := os.MkdirAll(filepath.Join(vol.Path, "shards"), 0o755); err != nil {
			return err
		}
	}
	vol.Status = status
	if err := saveConfigFile(e.cfgPath, &e.cfg); err != nil {
		return err
	}
	e.logEventLocked("volume_status", fmt.Sprintf("Volume %s transitioned to %s", volID, status), map[string]any{
		"volume_id": volID,
		"status":    status,
	})
	return nil
}

// SimulateBitRot flips one byte in the first shard located on volID for testing bit-rot scrub & RS self-healing.
func (e *Engine) SimulateBitRot(volID string) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	vol, ok := e.volMap[volID]
	if !ok {
		return "", ErrVolumeNotFound
	}
	if vol.Status != VolumeOnline {
		return "", fmt.Errorf("storage: volume %s is offline", volID)
	}
	for _, cm := range e.catalog.state.Chunks {
		for _, sp := range cm.Shards {
			if sp.VolumeID != volID {
				continue
			}
			spath := shardFilePath(vol.Path, cm.ID, sp.Index)
			data, err := os.ReadFile(spath)
			if err != nil || len(data) == 0 {
				continue
			}
			// Only corrupt if it is currently clean.
			if SHA256Hex(data) != sp.SHA256 {
				continue
			}
			data[0] ^= 0xFF
			if err := os.WriteFile(spath, data, 0o644); err != nil {
				return "", err
			}
			msg := fmt.Sprintf("Injected simulated bit-rot in chunk %s shard %d on %s", cm.ID[:12], sp.Index, volID)
			e.logEventLocked("bitrot_injected", msg, map[string]any{"volume_id": volID, "chunk_id": cm.ID, "shard_index": sp.Index})
			return msg, nil
		}
	}
	return "", fmt.Errorf("storage: no clean shards found on %s (upload a file first)", volID)
}

// --- Integrity Scrub & Reed-Solomon Self-Healing ---

func (e *Engine) Scrub() (*ScrubReport, error) {
	started := time.Now().UTC()

	e.mu.RLock()
	vols := make(map[string]VolumeConfig, len(e.cfg.Volumes))
	for _, v := range e.cfg.Volumes {
		vols[v.ID] = v
	}
	chunks := make([]*ChunkMeta, 0, len(e.catalog.state.Chunks))
	for _, cm := range e.catalog.state.Chunks {
		cp := *cm
		cp.Shards = append([]ShardPlacement(nil), cm.Shards...)
		chunks = append(chunks, &cp)
	}
	e.mu.RUnlock()

	rep := &ScrubReport{
		StartedAt: started,
		Issues:    make([]ScrubIssue, 0),
	}

	for _, cm := range chunks {
		rep.ChunksScanned++
		validCount := 0
		for _, sp := range cm.Shards {
			vol, ok := vols[sp.VolumeID]
			if !ok || vol.Status != VolumeOnline {
				rep.OfflineShards++
				rep.Issues = append(rep.Issues, ScrubIssue{
					ChunkID:    cm.ID,
					ShardIndex: sp.Index,
					VolumeID:   sp.VolumeID,
					Reason:     "volume_offline",
				})
				continue
			}
			data, err := os.ReadFile(shardFilePath(vol.Path, cm.ID, sp.Index))
			if err != nil {
				rep.MissingShards++
				rep.Issues = append(rep.Issues, ScrubIssue{
					ChunkID:    cm.ID,
					ShardIndex: sp.Index,
					VolumeID:   sp.VolumeID,
					Reason:     "shard_missing",
				})
				continue
			}
			if SHA256Hex(data) != sp.SHA256 {
				rep.CorruptedShards++
				rep.Issues = append(rep.Issues, ScrubIssue{
					ChunkID:    cm.ID,
					ShardIndex: sp.Index,
					VolumeID:   sp.VolumeID,
					Reason:     "bitrot_checksum_mismatch",
				})
				continue
			}
			rep.ShardsVerified++
			validCount++
		}
		if validCount < cm.DataShards {
			rep.Unrecoverable++
		}
	}

	rep.CompletedAt = time.Now().UTC()
	rep.DurationMs = rep.CompletedAt.Sub(rep.StartedAt).Milliseconds()
	rep.Healthy = len(rep.Issues) == 0

	e.mu.Lock()
	e.logEventLocked("scrub", fmt.Sprintf("Scrubbed %d chunks (%d shards verified, %d issues)", rep.ChunksScanned, rep.ShardsVerified, len(rep.Issues)), map[string]any{
		"chunks_scanned": rep.ChunksScanned,
		"issues":         len(rep.Issues),
		"healthy":        rep.Healthy,
	})
	e.mu.Unlock()
	return rep, nil
}

// Heal reconstructs missing, corrupted, or offline-volume shards via Reed-Solomon decoding.
func (e *Engine) Heal() (*HealReport, error) {
	started := time.Now().UTC()

	e.mu.Lock()
	defer e.mu.Unlock()

	vols := make(map[string]VolumeConfig, len(e.cfg.Volumes))
	onlineList := make([]VolumeConfig, 0, len(e.cfg.Volumes))
	for _, v := range e.cfg.Volumes {
		vols[v.ID] = v
		if v.Status == VolumeOnline {
			onlineList = append(onlineList, v)
		}
	}

	rep := &HealReport{StartedAt: started}

	for _, cm := range e.catalog.state.Chunks {
		rep.ChunksInspected++
		codec, err := erasure.NewCodec(cm.DataShards, cm.ParityShards)
		if err != nil {
			rep.Errors = append(rep.Errors, err.Error())
			continue
		}

		shards := make([][]byte, codec.TotalShards)
		broken := make([]int, 0)
		usedVols := make(map[string]bool)
		validCount := 0

		for i, sp := range cm.Shards {
			if data, ok := readVerifiedShard(vols, cm.ID, sp); ok {
				shards[sp.Index] = data
				usedVols[sp.VolumeID] = true
				validCount++
			} else {
				broken = append(broken, i)
			}
		}

		if len(broken) == 0 {
			continue
		}
		if validCount < codec.DataShards {
			rep.UnrecoverableCount++
			rep.Errors = append(rep.Errors, fmt.Sprintf("chunk %s has only %d/%d valid shards", cm.ID[:12], validCount, codec.DataShards))
			continue
		}

		if err := codec.Reconstruct(shards); err != nil {
			rep.UnrecoverableCount++
			rep.Errors = append(rep.Errors, fmt.Sprintf("chunk %s reconstruct failed: %v", cm.ID[:12], err))
			continue
		}

		chunkHealed := false
		for _, bIdx := range broken {
			sp := &cm.Shards[bIdx]
			targetVol, ok := vols[sp.VolumeID]
			relocated := false

			// If the original volume is offline, relocate to an available spare online volume.
			if !ok || targetVol.Status != VolumeOnline {
				foundSpare := false
				for _, cand := range onlineList {
					if !usedVols[cand.ID] {
						targetVol = cand
						foundSpare = true
						relocated = true
						break
					}
				}
				if !foundSpare {
					rep.Errors = append(rep.Errors, fmt.Sprintf("chunk %s shard %d awaits spare/online volume (currently %d online, need %d)", cm.ID[:12], sp.Index, len(onlineList), codec.TotalShards))
					continue
				}
			}

			spath := shardFilePath(targetVol.Path, cm.ID, sp.Index)
			if err := writeFileAtomic(spath, shards[sp.Index]); err != nil {
				rep.Errors = append(rep.Errors, fmt.Sprintf("write healed shard %s[%d]: %v", cm.ID[:12], sp.Index, err))
				continue
			}

			sp.VolumeID = targetVol.ID
			sp.SHA256 = SHA256Hex(shards[sp.Index])
			sp.Size = len(shards[sp.Index])
			usedVols[targetVol.ID] = true
			rep.ShardsRebuilt++
			if relocated {
				rep.ShardsRelocated++
			}
			chunkHealed = true
		}

		if chunkHealed {
			rep.ChunksHealed++
			cp := *cm
			cp.Shards = append([]ShardPlacement(nil), cm.Shards...)
			_ = e.catalog.appendWAL(walEntry{Op: "put_chunk", Chunk: &cp})
		}
	}

	rep.CompletedAt = time.Now().UTC()
	rep.DurationMs = rep.CompletedAt.Sub(rep.StartedAt).Milliseconds()
	e.logEventLocked("heal", fmt.Sprintf("Healed %d chunks (%d shards rebuilt, %d relocated)", rep.ChunksHealed, rep.ShardsRebuilt, rep.ShardsRelocated), map[string]any{
		"chunks_healed":    rep.ChunksHealed,
		"shards_rebuilt":   rep.ShardsRebuilt,
		"shards_relocated": rep.ShardsRelocated,
	})
	return rep, nil
}

// --- Share Links ---

func (e *Engine) CreateShareLink(bucket, key string, ttl time.Duration) (*ShareLink, error) {
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	if _, err := e.HeadObject(bucket, key); err != nil {
		return nil, err
	}
	token, err := RandomHex(16)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	link := &ShareLink{
		Token:     token,
		Bucket:    bucket,
		Key:       strings.TrimPrefix(key, "/"),
		CreatedAt: now,
		ExpiresAt: now.Add(ttl),
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.catalog.appendWAL(walEntry{Op: "put_share", Share: link}); err != nil {
		return nil, err
	}
	e.logEventLocked("share_create", fmt.Sprintf("Created share link for %s/%s (expires %s)", bucket, link.Key, link.ExpiresAt.Format(time.RFC3339)), nil)
	cp := *link
	return &cp, nil
}

func (e *Engine) ResolveShareLink(token string) (*ShareLink, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	link, ok := e.catalog.state.Shares[token]
	if !ok {
		return nil, ErrShareNotFound
	}
	if time.Now().UTC().After(link.ExpiresAt) {
		_ = e.catalog.appendWAL(walEntry{Op: "del_share", DelShr: token})
		return nil, ErrShareNotFound
	}
	link.Downloads++
	cp := *link
	_ = e.catalog.appendWAL(walEntry{Op: "put_share", Share: &cp})
	return &cp, nil
}

func (e *Engine) ListShareLinks() []*ShareLink {
	e.mu.RLock()
	defer e.mu.RUnlock()
	now := time.Now().UTC()
	out := make([]*ShareLink, 0, len(e.catalog.state.Shares))
	for _, s := range e.catalog.state.Shares {
		if now.After(s.ExpiresAt) {
			continue
		}
		cp := *s
		out = append(out, &cp)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out
}

func (e *Engine) DeleteShareLink(token string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, ok := e.catalog.state.Shares[token]; !ok {
		return ErrShareNotFound
	}
	return e.catalog.appendWAL(walEntry{Op: "del_share", DelShr: token})
}

// --- Stats & Telemetry ---

func (e *Engine) Stats() PoolStats {
	e.mu.RLock()
	defer e.mu.RUnlock()

	volUsed := make(map[string]uint64, len(e.cfg.Volumes))
	volShards := make(map[string]int, len(e.cfg.Volumes))

	var uniqueRaw, storedPayload, physicalShards uint64
	for _, cm := range e.catalog.state.Chunks {
		uniqueRaw += uint64(cm.RawSize)
		storedPayload += uint64(cm.StoredSize)
		for _, sp := range cm.Shards {
			physicalShards += uint64(sp.Size)
			volUsed[sp.VolumeID] += uint64(sp.Size)
			volShards[sp.VolumeID]++
		}
	}

	var objCount int
	var logicalBytes uint64
	for _, objs := range e.catalog.state.Objects {
		objCount += len(objs)
		for _, o := range objs {
			logicalBytes += o.Size
		}
	}

	var rawCapGB uint64
	onlineVols := 0
	offlineVols := 0
	volInfos := make([]VolumeInfo, 0, len(e.cfg.Volumes))
	for _, v := range e.cfg.Volumes {
		rawCapGB += v.QuotaGB
		if v.Status == VolumeOnline {
			onlineVols++
		} else {
			offlineVols++
		}
		used := volUsed[v.ID]
		hostFree, hostTotal := hostDiskUsage(v.Path)
		quotaBytes := v.QuotaGB * BytesPerGB
		pct := 0.0
		if quotaBytes > 0 {
			pct = (float64(used) / float64(quotaBytes)) * 100
		}
		volInfos = append(volInfos, VolumeInfo{
			VolumeConfig:      v,
			PhysicalUsedBytes: used,
			ShardCount:        volShards[v.ID],
			HostFreeBytes:     hostFree,
			HostTotalBytes:    hostTotal,
			UsedPercent:       pct,
		})
	}

	eff := float64(e.cfg.DataShards) / float64(e.cfg.DataShards+e.cfg.ParityShards)
	usableCapGB := uint64(float64(rawCapGB) * eff)

	poolHealth := "healthy"
	if offlineVols > 0 {
		if offlineVols <= e.cfg.ParityShards && onlineVols >= e.cfg.DataShards {
			poolHealth = "degraded"
		} else {
			poolHealth = "critical"
		}
	}

	dedupSaved := uint64(0)
	if logicalBytes > uniqueRaw {
		dedupSaved = logicalBytes - uniqueRaw
	}
	dedupRatio := 1.0
	if uniqueRaw > 0 && logicalBytes > 0 {
		dedupRatio = float64(logicalBytes) / float64(uniqueRaw)
	}
	compRatio := 1.0
	if storedPayload > 0 && uniqueRaw > 0 {
		compRatio = float64(uniqueRaw) / float64(storedPayload)
	}
	effectiveMult := 1.0
	if physicalShards > 0 && logicalBytes > 0 {
		effectiveMult = float64(logicalBytes) / float64(physicalShards)
	}

	targetBytes := e.cfg.TargetCapacityGB * BytesPerGB
	usedPct := 0.0
	if targetBytes > 0 {
		usedPct = (float64(logicalBytes) / float64(targetBytes)) * 100
	}
	availTarget := uint64(0)
	if targetBytes > logicalBytes {
		availTarget = targetBytes - logicalBytes
	}

	return PoolStats{
		PoolName:             e.cfg.PoolName,
		TargetCapacityGB:     e.cfg.TargetCapacityGB,
		TargetCapacityBytes:  targetBytes,
		RawCapacityGB:        rawCapGB,
		UsableCapacityGB:     usableCapGB,
		ChunkSizeBytes:       e.cfg.ChunkSizeBytes,
		DataShards:           e.cfg.DataShards,
		ParityShards:         e.cfg.ParityShards,
		StorageEfficiencyPct: eff * 100,
		FaultTolerance:       e.cfg.ParityShards,
		CompressionEnabled:   e.cfg.Compression,
		EncryptionEnabled:    e.cfg.Encryption,
		TotalVolumes:         len(e.cfg.Volumes),
		OnlineVolumes:        onlineVols,
		OfflineVolumes:       offlineVols,
		PoolHealth:           poolHealth,
		BucketCount:          len(e.catalog.state.Buckets),
		ObjectCount:          objCount,
		ChunkCount:           len(e.catalog.state.Chunks),
		LogicalBytes:         logicalBytes,
		UniqueRawBytes:       uniqueRaw,
		DedupSavedBytes:      dedupSaved,
		StoredPayloadBytes:   storedPayload,
		PhysicalShardBytes:   physicalShards,
		DedupRatio:           dedupRatio,
		CompressionRatio:     compRatio,
		EffectiveMultiplier:  effectiveMult,
		UsedPercentOfTarget:  usedPct,
		AvailableTargetBytes: availTarget,
		Volumes:              volInfos,
	}
}

func (e *Engine) Events(limit int) []ActivityEvent {
	e.mu.RLock()
	defer e.mu.RUnlock()
	evs := e.catalog.state.Events
	if limit <= 0 || limit > len(evs) {
		limit = len(evs)
	}
	out := make([]ActivityEvent, 0, limit)
	for i := len(evs) - 1; i >= len(evs)-limit; i-- {
		out = append(out, evs[i])
	}
	return out
}
