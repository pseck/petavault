package erasure

import (
	"errors"
	"fmt"
)

var (
	ErrInvalidShardCounts = errors.New("erasure: invalid data/parity shard counts")
	ErrTooFewShards       = errors.New("erasure: not enough surviving shards to reconstruct")
	ErrShardSizeMismatch  = errors.New("erasure: surviving shard sizes do not match")
	ErrInvalidShardSlice  = errors.New("erasure: shard slice length does not match K+M")
)

// Codec implements systematic Reed-Solomon erasure coding over GF(2^8) using a Cauchy
// parity matrix. Every KxK submatrix of the (K+M)xK encoding matrix is guaranteed invertible
// for any K + M <= 256, enabling arbitrary petabyte-scale profiles (e.g. 4+2, 8+2, 12+4, 16+4).
type Codec struct {
	DataShards   int
	ParityShards int
	TotalShards  int
	encMatrix    [][]byte // (K+M) x K matrix; top K rows are identity, bottom M rows are Cauchy
}

// NewCodec creates a Reed-Solomon codec with K data shards and M parity shards.
func NewCodec(dataShards, parityShards int) (*Codec, error) {
	if dataShards <= 0 || parityShards <= 0 || dataShards+parityShards > 256 {
		return nil, fmt.Errorf("%w: data=%d parity=%d (require K>0, M>0, K+M<=256)", ErrInvalidShardCounts, dataShards, parityShards)
	}
	total := dataShards + parityShards
	enc := make([][]byte, total)

	// Top K rows: Identity matrix I_K
	for r := 0; r < dataShards; r++ {
		row := make([]byte, dataShards)
		row[r] = 1
		enc[r] = row
	}

	// Bottom M rows: Cauchy matrix C[r][c] = 1 / (x_r ^ y_c)
	// x_r = r in [0, M-1], y_c = M + c in [M, M+K-1]
	for r := 0; r < parityShards; r++ {
		row := make([]byte, dataShards)
		for c := 0; c < dataShards; c++ {
			row[c] = gfInv(byte(r) ^ byte(parityShards+c))
		}
		enc[dataShards+r] = row
	}

	return &Codec{
		DataShards:   dataShards,
		ParityShards: parityShards,
		TotalShards:  total,
		encMatrix:    enc,
	}, nil
}

// Encode splits data into K equal-sized data shards and computes M parity shards.
// Returns K+M shards. Callers persist len(data) to unpad during Join.
func (c *Codec) Encode(data []byte) ([][]byte, error) {
	shardSize := (len(data) + c.DataShards - 1) / c.DataShards
	if shardSize == 0 {
		shardSize = 1
	}

	shards := make([][]byte, c.TotalShards)
	for i := 0; i < c.TotalShards; i++ {
		shards[i] = make([]byte, shardSize)
	}

	// Copy data into the K data shards (zero-padded automatically).
	for i := 0; i < c.DataShards; i++ {
		start := i * shardSize
		if start >= len(data) {
			break
		}
		end := start + shardSize
		if end > len(data) {
			end = len(data)
		}
		copy(shards[i], data[start:end])
	}

	// Compute M parity shards.
	for p := 0; p < c.ParityShards; p++ {
		row := c.encMatrix[c.DataShards+p]
		dst := shards[c.DataShards+p]
		for d := 0; d < c.DataShards; d++ {
			gfMulSliceXor(row[d], shards[d], dst)
		}
	}

	return shards, nil
}

// Reconstruct rebuilds all missing (nil or empty) shards in-place using any K surviving shards.
func (c *Codec) Reconstruct(shards [][]byte) error {
	if len(shards) != c.TotalShards {
		return ErrInvalidShardSlice
	}

	present := make([]int, 0, c.TotalShards)
	missingData := make([]int, 0, c.DataShards)
	missingParity := make([]int, 0, c.ParityShards)
	shardSize := 0

	for i, s := range shards {
		if len(s) == 0 {
			if i < c.DataShards {
				missingData = append(missingData, i)
			} else {
				missingParity = append(missingParity, i)
			}
			continue
		}
		if shardSize == 0 {
			shardSize = len(s)
		} else if len(s) != shardSize {
			return ErrShardSizeMismatch
		}
		present = append(present, i)
	}

	if len(missingData) == 0 && len(missingParity) == 0 {
		return nil
	}
	if len(present) < c.DataShards {
		return fmt.Errorf("%w: have %d, need %d", ErrTooFewShards, len(present), c.DataShards)
	}

	// Reconstruct any missing data shards using the first K surviving shards.
	if len(missingData) > 0 {
		useIdx := present[:c.DataShards]
		sub := make([][]byte, c.DataShards)
		for r, idx := range useIdx {
			row := make([]byte, c.DataShards)
			copy(row, c.encMatrix[idx])
			sub[r] = row
		}
		inv, err := invertMatrix(sub)
		if err != nil {
			return err
		}

		for _, d := range missingData {
			dst := make([]byte, shardSize)
			invRow := inv[d]
			for col, srcIdx := range useIdx {
				gfMulSliceXor(invRow[col], shards[srcIdx], dst)
			}
			shards[d] = dst
		}
	}

	// Recompute any missing parity shards from the now-complete K data shards.
	for _, pIdx := range missingParity {
		row := c.encMatrix[pIdx]
		dst := make([]byte, shardSize)
		for d := 0; d < c.DataShards; d++ {
			gfMulSliceXor(row[d], shards[d], dst)
		}
		shards[pIdx] = dst
	}

	return nil
}

// Verify checks whether all parity shards match the data shards.
func (c *Codec) Verify(shards [][]byte) (bool, error) {
	if len(shards) != c.TotalShards {
		return false, ErrInvalidShardSlice
	}
	shardSize := len(shards[0])
	if shardSize == 0 {
		return false, ErrShardSizeMismatch
	}
	for i := 1; i < c.TotalShards; i++ {
		if len(shards[i]) != shardSize {
			return false, ErrShardSizeMismatch
		}
	}

	check := make([]byte, shardSize)
	for p := 0; p < c.ParityShards; p++ {
		clear(check)
		row := c.encMatrix[c.DataShards+p]
		for d := 0; d < c.DataShards; d++ {
			gfMulSliceXor(row[d], shards[d], check)
		}
		parity := shards[c.DataShards+p]
		for i := range check {
			if check[i] != parity[i] {
				return false, nil
			}
		}
	}
	return true, nil
}

// Join concatenates the K data shards and trims to origSize bytes.
func (c *Codec) Join(shards [][]byte, origSize int) ([]byte, error) {
	if len(shards) < c.DataShards {
		return nil, ErrInvalidShardSlice
	}
	if origSize == 0 {
		return []byte{}, nil
	}
	out := make([]byte, 0, origSize)
	remaining := origSize
	for i := 0; i < c.DataShards && remaining > 0; i++ {
		if len(shards[i]) == 0 {
			return nil, ErrTooFewShards
		}
		take := len(shards[i])
		if take > remaining {
			take = remaining
		}
		out = append(out, shards[i][:take]...)
		remaining -= take
	}
	if len(out) != origSize {
		return nil, fmt.Errorf("erasure: reconstructed %d bytes, expected %d", len(out), origSize)
	}
	return out, nil
}

// invertMatrix inverts an n x n matrix over GF(2^8) using Gauss-Jordan elimination.
func invertMatrix(m [][]byte) ([][]byte, error) {
	n := len(m)
	aug := make([][]byte, n)
	for i := 0; i < n; i++ {
		row := make([]byte, 2*n)
		copy(row[:n], m[i])
		row[n+i] = 1
		aug[i] = row
	}

	for col := 0; col < n; col++ {
		pivot := -1
		for r := col; r < n; r++ {
			if aug[r][col] != 0 {
				pivot = r
				break
			}
		}
		if pivot == -1 {
			return nil, errors.New("erasure: singular matrix")
		}
		if pivot != col {
			aug[col], aug[pivot] = aug[pivot], aug[col]
		}

		// Scale pivot row so pivot element becomes 1.
		scale := gfInv(aug[col][col])
		if scale != 1 {
			for j := col; j < 2*n; j++ {
				aug[col][j] = gfMul(aug[col][j], scale)
			}
		}

		// Eliminate all other rows in this column.
		for r := 0; r < n; r++ {
			if r == col {
				continue
			}
			factor := aug[r][col]
			if factor == 0 {
				continue
			}
			for j := col; j < 2*n; j++ {
				aug[r][j] ^= gfMul(factor, aug[col][j])
			}
		}
	}

	inv := make([][]byte, n)
	for i := 0; i < n; i++ {
		inv[i] = make([]byte, n)
		copy(inv[i], aug[i][n:])
	}
	return inv, nil
}
