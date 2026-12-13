package provision

import (
	"fmt"
	"math"
)

// PlanInput captures user-tunable parameters for planning a software-defined storage deployment.
type PlanInput struct {
	TargetUsableGB     uint64  `json:"target_usable_gb"`
	DataShards         int     `json:"data_shards"`
	ParityShards       int     `json:"parity_shards"`
	DriveSizeGB        uint64  `json:"drive_size_gb"`        // Optional physical disk size (e.g. 22000 for 22TB HDD); 0 = software-virtualized volumes
	ExpectedDedupRatio float64 `json:"expected_dedup_ratio"` // e.g. 1.35
	ExpectedCompRatio  float64 `json:"expected_comp_ratio"`  // e.g. 1.25
	ChunkSizeMB        int     `json:"chunk_size_mb"`        // e.g. 4
}

// PlanResult contains full capacity, durability, memory, and rebuild estimates for a 1 PB software-defined pool.
type PlanResult struct {
	Input                  PlanInput `json:"input"`
	TargetUsableGB         uint64    `json:"target_usable_gb"`
	TargetUsablePB         float64   `json:"target_usable_pb"`
	RawRequiredGB          uint64    `json:"raw_required_gb"`
	RawRequiredPB          float64   `json:"raw_required_pb"`
	ParityOverheadGB       uint64    `json:"parity_overhead_gb"`
	StorageEfficiencyPct   float64   `json:"storage_efficiency_pct"`
	FaultTolerance         int       `json:"fault_tolerance"`
	StripeWidth            int       `json:"stripe_width"`
	RecommendedVolumes     int       `json:"recommended_volumes"`
	PerVolumeQuotaGB       uint64    `json:"per_volume_quota_gb"`
	EffectiveLogicalGB     uint64    `json:"effective_logical_gb"`
	EffectiveLogicalPB     float64   `json:"effective_logical_pb"`
	EstimatedChunks        uint64    `json:"estimated_chunks"`
	EstimatedMetadataRAMGB float64   `json:"estimated_metadata_ram_gb"`
	EstimatedCatalogDiskGB float64   `json:"estimated_catalog_disk_gb"`
	EstimatedRebuildHours  float64   `json:"estimated_rebuild_hours"`
	DurabilityEstimate     string    `json:"durability_estimate"`
	RecommendedProfile     string    `json:"recommended_profile"`
	Notes                  []string  `json:"notes"`
}

// BuildPlan calculates a complete software-defined storage architecture plan.
func BuildPlan(in PlanInput) PlanResult {
	if in.TargetUsableGB == 0 {
		in.TargetUsableGB = 1_000_000 // 1M GB (~1 PB)
	}
	if in.DataShards <= 0 {
		in.DataShards = 8
	}
	if in.ParityShards <= 0 {
		in.ParityShards = 2
	}
	if in.ExpectedDedupRatio < 1.0 {
		in.ExpectedDedupRatio = 1.0
	}
	if in.ExpectedCompRatio < 1.0 {
		in.ExpectedCompRatio = 1.0
	}
	if in.ChunkSizeMB <= 0 {
		in.ChunkSizeMB = 4
	}

	stripe := in.DataShards + in.ParityShards
	eff := float64(in.DataShards) / float64(stripe)
	rawReq := uint64(math.Ceil(float64(in.TargetUsableGB) / eff))
	parityOverhead := rawReq - in.TargetUsableGB

	recVols := stripe
	var perVolGB uint64
	if in.DriveSizeGB > 0 {
		neededBySize := int(math.Ceil(float64(rawReq) / float64(in.DriveSizeGB)))
		if neededBySize > recVols {
			recVols = neededBySize
		}
		perVolGB = in.DriveSizeGB
		rawReq = uint64(recVols) * perVolGB
	} else {
		perVolGB = (rawReq + uint64(recVols) - 1) / uint64(recVols)
	}

	effectiveLogical := uint64(float64(in.TargetUsableGB) * in.ExpectedDedupRatio * in.ExpectedCompRatio)

	// Estimate chunk count at target usable capacity (decimal GB -> bytes / chunkSize).
	chunkSizeBytes := uint64(in.ChunkSizeMB) * 1024 * 1024
	estChunks := (in.TargetUsableGB * 1_000_000_000) / chunkSizeBytes

	// ~280 bytes in-memory index per chunk + ~420 bytes on-disk catalog JSON/WAL footprint.
	estRAMGB := (float64(estChunks) * 280.0) / (1024 * 1024 * 1024)
	estCatalogGB := (float64(estChunks) * 420.0) / (1024 * 1024 * 1024)

	// Assume 200 MB/s sustained rebuild bandwidth per volume.
	rebuildHours := (float64(perVolGB) * 1000.0) / (200.0 * 3600.0)

	durability := "99.9999% (6 nines)"
	switch {
	case in.ParityShards >= 4:
		durability = "99.999999999% (11 nines)"
	case in.ParityShards == 3:
		durability = "99.99999999% (10 nines)"
	case in.ParityShards == 2:
		durability = "99.9999999% (9 nines)"
	}

	profile := "custom"
	switch {
	case in.DataShards == 4 && in.ParityShards == 2:
		profile = "compact"
	case in.DataShards == 8 && in.ParityShards == 2:
		profile = "balanced"
	case in.DataShards == 8 && in.ParityShards == 4:
		profile = "high-durability"
	case in.DataShards == 16 && in.ParityShards == 4:
		profile = "ultra-density"
	}

	notes := []string{
		fmt.Sprintf("Pure software-defined Reed-Solomon (%d+%d) eliminates hardware RAID controllers and write-hole corruption.", in.DataShards, in.ParityShards),
		fmt.Sprintf("Survives up to %d simultaneous volume failures while continuing uninterrupted reads via on-the-fly shard reconstruction.", in.ParityShards),
		fmt.Sprintf("At %d MiB chunk size, 1M GB requires ~%.1fM unique chunks (~%.1f GB RAM for full in-memory index; increase chunk size to 16-64 MiB to cut RAM 4-16x).", in.ChunkSizeMB, float64(estChunks)/1e6, estRAMGB),
		fmt.Sprintf("Combined %.2fx dedup and %.2fx compression yields ~%.2f PB effective logical capacity on %.2f PB raw storage.", in.ExpectedDedupRatio, in.ExpectedCompRatio, float64(effectiveLogical)/1_000_000.0, float64(rawReq)/1_000_000.0),
		"Keep metadata/WAL on mirrored NVMe SSDs while bulk shard volumes span software pools, JBOD XFS mounts, or distributed network volumes.",
	}

	return PlanResult{
		Input:                  in,
		TargetUsableGB:         in.TargetUsableGB,
		TargetUsablePB:         float64(in.TargetUsableGB) / 1_000_000.0,
		RawRequiredGB:          rawReq,
		RawRequiredPB:          float64(rawReq) / 1_000_000.0,
		ParityOverheadGB:       parityOverhead,
		StorageEfficiencyPct:   eff * 100.0,
		FaultTolerance:         in.ParityShards,
		StripeWidth:            stripe,
		RecommendedVolumes:     recVols,
		PerVolumeQuotaGB:       perVolGB,
		EffectiveLogicalGB:     effectiveLogical,
		EffectiveLogicalPB:     float64(effectiveLogical) / 1_000_000.0,
		EstimatedChunks:        estChunks,
		EstimatedMetadataRAMGB: math.Round(estRAMGB*100) / 100,
		EstimatedCatalogDiskGB: math.Round(estCatalogGB*100) / 100,
		EstimatedRebuildHours:  math.Round(rebuildHours*10) / 10,
		DurabilityEstimate:     durability,
		RecommendedProfile:     profile,
		Notes:                  notes,
	}
}
