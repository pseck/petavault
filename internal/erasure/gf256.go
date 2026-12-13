package erasure

// GF(2^8) finite field arithmetic using primitive polynomial x^8 + x^4 + x^3 + x^2 + 1 (0x11d).
// Lookup tables are precomputed at init time for branchless, L1-cache-friendly erasure coding.

const gfPoly = 0x11d

var (
	expTable [512]byte
	logTable [256]byte
	mulTable [256][256]byte
)

func init() {
	x := 1
	for i := 0; i < 255; i++ {
		expTable[i] = byte(x)
		logTable[x] = byte(i)
		x <<= 1
		if x&0x100 != 0 {
			x ^= gfPoly
		}
	}
	for i := 255; i < 512; i++ {
		expTable[i] = expTable[i-255]
	}

	for a := 0; a < 256; a++ {
		for b := 0; b < 256; b++ {
			if a == 0 || b == 0 {
				mulTable[a][b] = 0
			} else {
				mulTable[a][b] = expTable[int(logTable[a])+int(logTable[b])]
			}
		}
	}
}

func gfMul(a, b byte) byte {
	return mulTable[a][b]
}

func gfInv(a byte) byte {
	if a == 0 {
		panic("erasure: division by zero in GF(2^8)")
	}
	return expTable[255-int(logTable[a])]
}

func gfDiv(a, b byte) byte {
	if b == 0 {
		panic("erasure: division by zero in GF(2^8)")
	}
	if a == 0 {
		return 0
	}
	return expTable[int(logTable[a])+255-int(logTable[b])]
}

// gfMulSliceXor computes dst[i] ^= coeff * src[i] in GF(2^8).
func gfMulSliceXor(coeff byte, src, dst []byte) {
	if coeff == 0 {
		return
	}
	if coeff == 1 {
		for i, v := range src {
			dst[i] ^= v
		}
		return
	}
	row := &mulTable[coeff]
	for i, v := range src {
		dst[i] ^= row[v]
	}
}
