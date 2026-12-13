package storage

import "time"

const (
	DefaultTargetCapacityGB = 1_000_000 // 1,000,000 GB (~1 Petabyte)
	DefaultChunkSizeBytes   = 4 * 1024 * 1024
	BytesPerGB              = 1_000_000_000 // Decimal GB (1M GB = 1 PB)
)

const (
	VolumeOnline   = "online"
	VolumeOffline  = "offline"
	VolumeDegraded = "degraded"
)

// Config defines the software-defined storage pool configuration saved in petavault.json.
type Config struct {
	PoolName         string         `json:"pool_name"`
	RootDir          string         `json:"root_dir"`
	TargetCapacityGB uint64         `json:"target_capacity_gb"`
	ChunkSizeBytes   int            `json:"chunk_size_bytes"`
	DataShards       int            `json:"data_shards"`
	ParityShards     int            `json:"parity_shards"`
	Compression      bool           `json:"compression"`
	Encryption       bool           `json:"encryption"`
	MasterKeyHex     string         `json:"master_key_hex"`
	AccessKey        string         `json:"access_key"`
	SecretKey        string         `json:"secret_key"`
	RequireS3Auth    bool           `json:"require_s3_auth"`
	CreatedAt        time.Time      `json:"created_at"`
	Volumes          []VolumeConfig `json:"volumes"`
}

// VolumeConfig represents a single software-defined storage volume (local directory, mounted disk, or virtual pool member).
type VolumeConfig struct {
	ID      string    `json:"id"`
	Path    string    `json:"path"`
	QuotaGB uint64    `json:"quota_gb"`
	Status  string    `json:"status"`
	Tier    string    `json:"tier"`
	AddedAt time.Time `json:"added_at"`
}

// VolumeInfo augments VolumeConfig with live physical usage and shard counters.
type VolumeInfo struct {
	VolumeConfig
	PhysicalUsedBytes uint64  `json:"physical_used_bytes"`
	ShardCount        int     `json:"shard_count"`
	HostFreeBytes     uint64  `json:"host_free_bytes"`
	HostTotalBytes    uint64  `json:"host_total_bytes"`
	UsedPercent       float64 `json:"used_percent"`
}

// Bucket represents an S3 / Drive container.
type Bucket struct {
	Name         string    `json:"name"`
	CreatedAt    time.Time `json:"created_at"`
	ObjectCount  int       `json:"object_count"`
	LogicalBytes uint64    `json:"logical_bytes"`
}

// ObjectMeta stores the manifest of an object as an ordered list of content-addressed chunks.
type ObjectMeta struct {
	Bucket      string            `json:"bucket"`
	Key         string            `json:"key"`
	Size        uint64            `json:"size"`
	ETag        string            `json:"etag"`
	ContentType string            `json:"content_type"`
	Chunks      []string          `json:"chunks"`
	CreatedAt   time.Time         `json:"created_at"`
	UpdatedAt   time.Time         `json:"updated_at"`
	Metadata    map[string]string `json:"metadata,omitempty"`
}

// ShardPlacement records which software volume holds a given Reed-Solomon shard and its SHA-256 digest.
type ShardPlacement struct {
	Index    int    `json:"index"`
	VolumeID string `json:"volume_id"`
	SHA256   string `json:"sha256"`
	Size     int    `json:"size"`
}

// ChunkMeta records metadata for a single content-addressed, deduplicated, erasure-coded chunk.
type ChunkMeta struct {
	ID           string           `json:"id"`
	RawSize      int              `json:"raw_size"`
	StoredSize   int              `json:"stored_size"`
	Compressed   bool             `json:"compressed"`
	Encrypted    bool             `json:"encrypted"`
	DataShards   int              `json:"data_shards"`
	ParityShards int              `json:"parity_shards"`
	ShardSize    int              `json:"shard_size"`
	Shards       []ShardPlacement `json:"shards"`
	RefCount     int              `json:"ref_count"`
	CreatedAt    time.Time        `json:"created_at"`
}

// ShareLink provides temporary unauthenticated download access to a single object.
type ShareLink struct {
	Token     string    `json:"token"`
	Bucket    string    `json:"bucket"`
	Key       string    `json:"key"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
	Downloads int       `json:"downloads"`
}

// ActivityEvent records auditable storage operations.
type ActivityEvent struct {
	Timestamp time.Time      `json:"timestamp"`
	Kind      string         `json:"kind"`
	Message   string         `json:"message"`
	Details   map[string]any `json:"details,omitempty"`
}

// PoolStats summarizes 1 PB pool capacity, deduplication, compression, erasure coding, and volume health.
type PoolStats struct {
	PoolName               string       `json:"pool_name"`
	TargetCapacityGB       uint64       `json:"target_capacity_gb"`
	TargetCapacityBytes    uint64       `json:"target_capacity_bytes"`
	RawCapacityGB          uint64       `json:"raw_capacity_gb"`
	UsableCapacityGB       uint64       `json:"usable_capacity_gb"`
	ChunkSizeBytes         int          `json:"chunk_size_bytes"`
	DataShards             int          `json:"data_shards"`
	ParityShards           int          `json:"parity_shards"`
	StorageEfficiencyPct   float64      `json:"storage_efficiency_pct"`
	FaultTolerance         int          `json:"fault_tolerance"`
	CompressionEnabled     bool         `json:"compression_enabled"`
	EncryptionEnabled      bool         `json:"encryption_enabled"`
	TotalVolumes           int          `json:"total_volumes"`
	OnlineVolumes          int          `json:"online_volumes"`
	OfflineVolumes         int          `json:"offline_volumes"`
	PoolHealth             string       `json:"pool_health"`
	BucketCount            int          `json:"bucket_count"`
	ObjectCount            int          `json:"object_count"`
	ChunkCount             int          `json:"chunk_count"`
	LogicalBytes           uint64       `json:"logical_bytes"`
	UniqueRawBytes         uint64       `json:"unique_raw_bytes"`
	DedupSavedBytes        uint64       `json:"dedup_saved_bytes"`
	StoredPayloadBytes     uint64       `json:"stored_payload_bytes"`
	PhysicalShardBytes     uint64       `json:"physical_shard_bytes"`
	DedupRatio             float64      `json:"dedup_ratio"`
	CompressionRatio       float64      `json:"compression_ratio"`
	EffectiveMultiplier    float64      `json:"effective_multiplier"`
	UsedPercentOfTarget    float64      `json:"used_percent_of_target"`
	AvailableTargetBytes   uint64       `json:"available_target_bytes"`
	Volumes                []VolumeInfo `json:"volumes"`
}

// ScrubIssue describes a single missing or corrupted shard discovered during a bit-rot scrub.
type ScrubIssue struct {
	ChunkID    string `json:"chunk_id"`
	ShardIndex int    `json:"shard_index"`
	VolumeID   string `json:"volume_id"`
	Reason     string `json:"reason"`
}

// ScrubReport summarizes a full pool integrity scrub.
type ScrubReport struct {
	StartedAt        time.Time    `json:"started_at"`
	CompletedAt      time.Time    `json:"completed_at"`
	DurationMs       int64        `json:"duration_ms"`
	ChunksScanned    int          `json:"chunks_scanned"`
	ShardsVerified   int          `json:"shards_verified"`
	MissingShards    int          `json:"missing_shards"`
	CorruptedShards  int          `json:"corrupted_shards"`
	OfflineShards    int          `json:"offline_shards"`
	Unrecoverable    int          `json:"unrecoverable_chunks"`
	Healthy          bool         `json:"healthy"`
	Issues           []ScrubIssue `json:"issues"`
}

// HealReport summarizes a Reed-Solomon self-healing pass across the storage pool.
type HealReport struct {
	StartedAt          time.Time `json:"started_at"`
	CompletedAt        time.Time `json:"completed_at"`
	DurationMs         int64     `json:"duration_ms"`
	ChunksInspected    int       `json:"chunks_inspected"`
	ChunksHealed       int       `json:"chunks_healed"`
	ShardsRebuilt      int       `json:"shards_rebuilt"`
	ShardsRelocated    int       `json:"shards_relocated"`
	UnrecoverableCount int       `json:"unrecoverable_chunks"`
	Errors             []string  `json:"errors,omitempty"`
}

// ProfilePreset defines named Reed-Solomon and volume topology presets for 1 PB deployments.
type ProfilePreset struct {
	Name         string
	DataShards   int
	ParityShards int
	VolumeCount  int
	Description  string
}

var Profiles = map[string]ProfilePreset{
	"compact": {
		Name:         "compact",
		DataShards:   4,
		ParityShards: 2,
		VolumeCount:  6,
		Description:  "6 volumes, RS(4+2), 66.7% efficiency, tolerates 2 simultaneous volume failures",
	},
	"balanced": {
		Name:         "balanced",
		DataShards:   8,
		ParityShards: 2,
		VolumeCount:  10,
		Description:  "10 volumes, RS(8+2), 80.0% efficiency, tolerates 2 simultaneous volume failures (recommended for 1 PB)",
	},
	"high-durability": {
		Name:         "high-durability",
		DataShards:   8,
		ParityShards: 4,
		VolumeCount:  12,
		Description:  "12 volumes, RS(8+4), 66.7% efficiency, tolerates 4 simultaneous volume failures",
	},
	"ultra-density": {
		Name:         "ultra-density",
		DataShards:   16,
		ParityShards: 4,
		VolumeCount:  20,
		Description:  "20 volumes, RS(16+4), 80.0% efficiency, tolerates 4 simultaneous volume failures (max PB density)",
	},
}
