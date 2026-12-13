package storage

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func TestEngineDedupCompressionEncryptionAndHeal(t *testing.T) {
	dir := t.TempDir()
	eng, err := InitPool(InitOptions{
		RootDir:          dir,
		PoolName:         "test-1pb",
		TargetCapacityGB: 1_000_000,
		ChunkSizeBytes:   64 * 1024,
		DataShards:       8,
		ParityShards:     2,
		VolumeCount:      10,
		Compression:      true,
		Encryption:       true,
		CreateDefaultBkt: true,
	})
	if err != nil {
		t.Fatalf("InitPool: %v", err)
	}
	defer eng.Close()

	// Verify 1M GB (1 PB) logical target capacity.
	st := eng.Stats()
	if st.TargetCapacityGB != 1_000_000 || st.UsableCapacityGB < 1_000_000 {
		t.Fatalf("expected >= 1M GB usable capacity, got target=%d usable=%d", st.TargetCapacityGB, st.UsableCapacityGB)
	}

	// Upload a compressible payload twice under different keys to test dedup + compression.
	payload := bytes.Repeat([]byte("PetaVault software-defined 1PB cloud storage block!\n"), 4000) // ~208 KB
	obj1, err := eng.PutObject("drive", "docs/report-v1.txt", "text/plain", bytes.NewReader(payload), map[string]string{"author": "alice"})
	if err != nil {
		t.Fatalf("PutObject v1: %v", err)
	}
	if obj1.Size != uint64(len(payload)) {
		t.Fatalf("size mismatch: got %d want %d", obj1.Size, len(payload))
	}

	_, err = eng.PutObject("drive", "docs/report-v2.txt", "text/plain", bytes.NewReader(payload), nil)
	if err != nil {
		t.Fatalf("PutObject v2: %v", err)
	}

	st = eng.Stats()
	if st.DedupSavedBytes == 0 || st.DedupRatio < 1.9 {
		t.Fatalf("expected deduplication savings, got saved=%d ratio=%.2f", st.DedupSavedBytes, st.DedupRatio)
	}
	if st.CompressionRatio <= 2.0 {
		t.Fatalf("expected strong compression on repetitive text, got %.2f", st.CompressionRatio)
	}

	// Test Range read.
	var rangeBuf bytes.Buffer
	if _, n, err := eng.GetObjectRange("drive", "docs/report-v1.txt", 100, 199, &rangeBuf); err != nil || n != 100 {
		t.Fatalf("GetObjectRange: n=%d err=%v", n, err)
	}
	if !bytes.Equal(rangeBuf.Bytes(), payload[100:200]) {
		t.Fatalf("range read bytes mismatch")
	}

	// Simulate 2 simultaneous volume failures (RS 8+2 tolerates 2 failures!).
	if err := eng.SetVolumeStatus("vol-01", VolumeOffline); err != nil {
		t.Fatal(err)
	}
	if err := eng.SetVolumeStatus("vol-02", VolumeOffline); err != nil {
		t.Fatal(err)
	}

	st = eng.Stats()
	if st.PoolHealth != "degraded" {
		t.Fatalf("expected degraded pool health, got %s", st.PoolHealth)
	}

	// Reads must still succeed seamlessly via Reed-Solomon on-the-fly reconstruction!
	var readBuf bytes.Buffer
	if _, err := eng.GetObject("drive", "docs/report-v1.txt", &readBuf); err != nil {
		t.Fatalf("GetObject with 2 offline volumes failed: %v", err)
	}
	if !bytes.Equal(readBuf.Bytes(), payload) {
		t.Fatalf("reconstructed object mismatch")
	}

	// Bring volumes back online, then inject silent bit-rot on vol-03.
	_ = eng.SetVolumeStatus("vol-01", VolumeOnline)
	_ = eng.SetVolumeStatus("vol-02", VolumeOnline)

	if _, err := eng.SimulateBitRot("vol-03"); err != nil {
		t.Fatalf("SimulateBitRot: %v", err)
	}

	// Scrub must detect the corrupted shard.
	scrubRep, err := eng.Scrub()
	if err != nil {
		t.Fatalf("Scrub: %v", err)
	}
	if scrubRep.Healthy || scrubRep.CorruptedShards == 0 {
		t.Fatalf("expected scrub to detect bit-rot, got %+v", scrubRep)
	}

	// Heal must repair the corrupted shard via Reed-Solomon!
	healRep, err := eng.Heal()
	if err != nil {
		t.Fatalf("Heal: %v", err)
	}
	if healRep.ShardsRebuilt == 0 {
		t.Fatalf("expected Heal to rebuild corrupted shard, got %+v", healRep)
	}

	// Post-heal scrub must be 100% healthy.
	scrubRep2, err := eng.Scrub()
	if err != nil {
		t.Fatalf("Scrub2: %v", err)
	}
	if !scrubRep2.Healthy {
		t.Fatalf("expected healthy pool after heal, got %+v", scrubRep2)
	}

	// Test ShareLink + WAL persistence across reopen.
	link, err := eng.CreateShareLink("drive", "docs/report-v1.txt", time.Hour)
	if err != nil {
		t.Fatalf("CreateShareLink: %v", err)
	}
	if err := eng.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopen pool from disk and verify full catalog + object recovery.
	eng2, err := OpenPool(dir)
	if err != nil {
		t.Fatalf("OpenPool: %v", err)
	}
	defer eng2.Close()

	resolved, err := eng2.ResolveShareLink(link.Token)
	if err != nil || resolved.Key != "docs/report-v1.txt" {
		t.Fatalf("ResolveShareLink after reopen: %+v err=%v", resolved, err)
	}

	var reopenBuf bytes.Buffer
	if _, err := eng2.GetObject("drive", "docs/report-v2.txt", &reopenBuf); err != nil {
		t.Fatalf("GetObject after reopen: %v", err)
	}
	if !bytes.Equal(reopenBuf.Bytes(), payload) {
		t.Fatalf("reopened payload mismatch")
	}

	// Test folder prefix listing.
	objs, prefixes, err := eng2.ListObjects("drive", "", "/", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(objs) != 0 || len(prefixes) != 1 || prefixes[0] != "docs/" {
		t.Fatalf("unexpected prefix listing: objs=%d prefixes=%v", len(objs), prefixes)
	}

	// Test DeleteObject garbage-collects chunks when refcount reaches 0.
	if err := eng2.DeleteObject("drive", "docs/report-v1.txt"); err != nil {
		t.Fatal(err)
	}
	if eng2.Stats().ChunkCount == 0 {
		t.Fatalf("chunks should still exist while report-v2 references them")
	}
	if err := eng2.DeleteObject("drive", "docs/report-v2.txt"); err != nil {
		t.Fatal(err)
	}
	if eng2.Stats().ChunkCount != 0 {
		t.Fatalf("expected all chunks garbage-collected, got %d", eng2.Stats().ChunkCount)
	}

	// Test zero-copy clone.
	_, err = eng2.PutObject("drive", "a.txt", "text/plain", strings.NewReader("hello petabyte"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng2.CopyObject("drive", "a.txt", "drive", "b.txt"); err != nil {
		t.Fatal(err)
	}
	if eng2.Stats().ObjectCount != 2 || eng2.Stats().ChunkCount != 1 {
		t.Fatalf("expected 2 objects sharing 1 chunk, got objects=%d chunks=%d", eng2.Stats().ObjectCount, eng2.Stats().ChunkCount)
	}
}
