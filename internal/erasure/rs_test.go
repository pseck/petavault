package erasure

import (
	"bytes"
	"crypto/rand"
	"testing"
)

func TestReedSolomonProfiles(t *testing.T) {
	profiles := []struct {
		name   string
		k, m   int
		size   int
		drop   []int
	}{
		{"4+2 drop 2 data", 4, 2, 65537, []int{0, 3}},
		{"4+2 drop 1 data 1 parity", 4, 2, 1024, []int{1, 5}},
		{"8+2 drop 2 data", 8, 2, 262145, []int{2, 7}},
		{"8+4 drop 4 mixed", 8, 4, 131072, []int{0, 4, 7, 10}},
		{"12+4 drop 4 data", 12, 4, 500001, []int{0, 3, 8, 11}},
		{"16+4 drop 4 data (petabyte profile)", 16, 4, 1048579, []int{1, 5, 11, 15}},
		{"empty payload", 8, 2, 0, []int{0, 1}},
		{"tiny payload", 8, 2, 3, []int{0, 2}},
	}

	for _, tc := range profiles {
		t.Run(tc.name, func(t *testing.T) {
			codec, err := NewCodec(tc.k, tc.m)
			if err != nil {
				t.Fatalf("NewCodec: %v", err)
			}

			orig := make([]byte, tc.size)
			if _, err := rand.Read(orig); err != nil {
				t.Fatalf("rand.Read: %v", err)
			}

			shards, err := codec.Encode(orig)
			if err != nil {
				t.Fatalf("Encode: %v", err)
			}

			ok, err := codec.Verify(shards)
			if err != nil || !ok {
				t.Fatalf("Verify fresh shards: ok=%v err=%v", ok, err)
			}

			// Snapshot originals to verify exact shard-for-shard reconstruction.
			originals := make([][]byte, len(shards))
			for i := range shards {
				originals[i] = append([]byte(nil), shards[i]...)
			}

			// Drop shards to simulate simultaneous volume failures.
			for _, idx := range tc.drop {
				shards[idx] = nil
			}

			if err := codec.Reconstruct(shards); err != nil {
				t.Fatalf("Reconstruct: %v", err)
			}

			for i := range shards {
				if !bytes.Equal(shards[i], originals[i]) {
					t.Fatalf("reconstructed shard %d differs from original", i)
				}
			}

			ok, err = codec.Verify(shards)
			if err != nil || !ok {
				t.Fatalf("Verify reconstructed shards: ok=%v err=%v", ok, err)
			}

			joined, err := codec.Join(shards, len(orig))
			if err != nil {
				t.Fatalf("Join: %v", err)
			}
			if !bytes.Equal(joined, orig) {
				t.Fatalf("joined payload mismatch")
			}
		})
	}
}

func TestReedSolomonTooManyDrops(t *testing.T) {
	codec, err := NewCodec(8, 2)
	if err != nil {
		t.Fatal(err)
	}
	shards, err := codec.Encode([]byte("petavault-durability-test"))
	if err != nil {
		t.Fatal(err)
	}
	shards[0] = nil
	shards[1] = nil
	shards[2] = nil
	if err := codec.Reconstruct(shards); err == nil {
		t.Fatal("expected error when dropping more than M parity shards")
	}
}

func TestReedSolomonDetectBitRot(t *testing.T) {
	codec, err := NewCodec(8, 2)
	if err != nil {
		t.Fatal(err)
	}
	shards, err := codec.Encode(bytes.Repeat([]byte("A"), 4096))
	if err != nil {
		t.Fatal(err)
	}
	shards[3][42] ^= 0xFF
	ok, err := codec.Verify(shards)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Fatal("expected Verify to detect single-byte bit-rot")
	}
}
