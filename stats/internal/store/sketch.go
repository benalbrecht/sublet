package store

import (
	"encoding/binary"
	"fmt"
	"math"
	"math/bits"
	"slices"
)

const (
	histBins       = 160
	histMinMS      = 0.1
	histMaxMS      = 60000.0
	histBlobVer    = 1
	hllPrecision   = 10
	hllRegisters   = 1 << hllPrecision // 1024 bytes when dense
	hllSparseLimit = 256
	hllModeEmpty   = 0
	hllModeSparse  = 1
	hllModeDense   = 2
)

var (
	histLogMin   = math.Log(histMinMS)
	histLogSpan  = math.Log(histMaxMS) - histLogMin
	histLogBins  = float64(histBins - 2) // bins 1..histBins-2 cover [histMinMS, histMaxMS)
	histBinEdges [histBins + 1]float64
	hllAlphaM    = 0.7213 / (1.0 + 1.079/float64(hllRegisters))
)

func init() {
	histBinEdges[0] = 0
	histBinEdges[1] = histMinMS
	for i := 2; i < histBins; i++ {
		frac := float64(i-1) / histLogBins
		histBinEdges[i] = math.Exp(histLogMin + frac*histLogSpan)
	}
	histBinEdges[histBins] = histMaxMS * 2
}

// LogHistogram is a fixed-size, mergeable log-linear latency histogram covering
// 0.1ms..60s in 160 uint32 bins (~4% max relative bin width, 640 bytes in memory).
type LogHistogram struct {
	bins  [histBins]uint32
	total uint64
}

// Add records one latency observation in milliseconds.
func (h *LogHistogram) Add(ms float64) {
	idx := histBinIndex(ms)
	if h.bins[idx] < math.MaxUint32 {
		h.bins[idx]++
	}
	h.total++
}

// Merge adds all counts from other into h.
func (h *LogHistogram) Merge(other *LogHistogram) {
	if other == nil || other.total == 0 {
		return
	}
	for i, c := range other.bins {
		if c == 0 {
			continue
		}
		sum := uint64(h.bins[i]) + uint64(c)
		if sum > math.MaxUint32 {
			h.bins[i] = math.MaxUint32
		} else {
			h.bins[i] = uint32(sum)
		}
	}
	h.total += other.total
}

// Total returns the total number of observations recorded.
func (h *LogHistogram) Total() uint64 {
	if h == nil {
		return 0
	}
	return h.total
}

// Quantile estimates the q-th quantile (0 <= q <= 1) in milliseconds.
func (h *LogHistogram) Quantile(q float64) float64 {
	if h == nil || h.total == 0 {
		return 0
	}
	q = max(0.0, min(1.0, q))
	target := q * float64(h.total)
	var cum uint64
	for i, c := range h.bins {
		if c == 0 {
			continue
		}
		prev := cum
		cum += uint64(c)
		if float64(cum) >= target {
			lo := histBinEdges[i]
			hi := histBinEdges[i+1]
			if i == histBins-1 {
				return histMaxMS
			}
			frac := (target - float64(prev)) / float64(c)
			frac = max(0.0, min(1.0, frac))
			return lo + frac*(hi-lo)
		}
	}
	return histMaxMS
}

// MarshalBinary encodes non-zero bins in a compact sparse varint format.
func (h *LogHistogram) MarshalBinary() []byte {
	if h == nil || h.total == 0 {
		return nil
	}
	nonZero := 0
	for _, c := range h.bins {
		if c > 0 {
			nonZero++
		}
	}
	buf := make([]byte, 0, 2+nonZero*6)
	buf = append(buf, histBlobVer)
	buf = binary.AppendUvarint(buf, uint64(nonZero))
	for i, c := range h.bins {
		if c == 0 {
			continue
		}
		buf = binary.AppendUvarint(buf, uint64(i))
		buf = binary.AppendUvarint(buf, uint64(c))
	}
	return buf
}

// UnmarshalBinary decodes a compact sparse varint histogram blob.
func (h *LogHistogram) UnmarshalBinary(data []byte) error {
	*h = LogHistogram{}
	if len(data) == 0 {
		return nil
	}
	if data[0] != histBlobVer {
		return fmt.Errorf("unsupported histogram version %d", data[0])
	}
	pos := 1
	count, n := binary.Uvarint(data[pos:])
	if n <= 0 || count > histBins {
		return fmt.Errorf("invalid histogram bin count")
	}
	pos += n
	for range count {
		idx, n1 := binary.Uvarint(data[pos:])
		if n1 <= 0 || idx >= histBins {
			return fmt.Errorf("invalid histogram bin index")
		}
		pos += n1
		val, n2 := binary.Uvarint(data[pos:])
		if n2 <= 0 || val > math.MaxUint32 {
			return fmt.Errorf("invalid histogram bin value")
		}
		pos += n2
		h.bins[idx] = uint32(val)
		h.total += val
	}
	return nil
}

func histBinIndex(ms float64) int {
	if math.IsNaN(ms) || ms <= histMinMS {
		return 0
	}
	if ms >= histMaxMS {
		return histBins - 1
	}
	pos := (math.Log(ms) - histLogMin) / histLogSpan * histLogBins
	idx := 1 + int(pos)
	if idx < 1 {
		return 1
	}
	if idx >= histBins-1 {
		return histBins - 2
	}
	return idx
}

// VisitorSketch is a sparse-to-dense HyperLogLog (p=10, 1 KB dense).
// Below 256 unique visitors it stores exact sorted 64-bit hashes; above 256 it
// promotes to a fixed 1024-byte HLL register array (±3.25% standard error).
type VisitorSketch struct {
	sparse []uint64
	dense  *[hllRegisters]uint8
}

// Add hashes and inserts a visitor identifier (empty strings are ignored).
func (v *VisitorSketch) Add(visitorHash string) {
	if visitorHash == "" {
		return
	}
	v.addHash(mixHash64(visitorHash))
}

func (v *VisitorSketch) addHash(h uint64) {
	if v.dense != nil {
		addHLLRegister(v.dense, h)
		return
	}
	idx, found := slices.BinarySearch(v.sparse, h)
	if found {
		return
	}
	if len(v.sparse) >= hllSparseLimit {
		v.promote()
		addHLLRegister(v.dense, h)
		return
	}
	v.sparse = slices.Insert(v.sparse, idx, h)
}

func (v *VisitorSketch) promote() {
	if v.dense != nil {
		return
	}
	var regs [hllRegisters]uint8
	for _, h := range v.sparse {
		addHLLRegister(&regs, h)
	}
	v.dense = &regs
	v.sparse = nil
}

// Merge unions other into v.
func (v *VisitorSketch) Merge(other *VisitorSketch) {
	if other == nil {
		return
	}
	if other.dense != nil {
		v.promote()
		for i, r := range other.dense {
			if r > v.dense[i] {
				v.dense[i] = r
			}
		}
		return
	}
	if len(other.sparse) == 0 {
		return
	}
	if v.dense != nil {
		for _, h := range other.sparse {
			addHLLRegister(v.dense, h)
		}
		return
	}
	for _, h := range other.sparse {
		v.addHash(h)
	}
}

// Count returns the exact distinct count in sparse mode or the HLL estimate in dense mode.
func (v *VisitorSketch) Count() int64 {
	if v == nil {
		return 0
	}
	if v.dense == nil {
		return int64(len(v.sparse))
	}
	var sum float64
	var zeros int
	for _, r := range v.dense {
		sum += math.Ldexp(1.0, -int(r))
		if r == 0 {
			zeros++
		}
	}
	m := float64(hllRegisters)
	est := hllAlphaM * m * m / sum
	if est <= 2.5*m && zeros > 0 {
		est = m * math.Log(m/float64(zeros))
	}
	return int64(math.Round(est))
}

// MarshalBinary encodes VisitorSketch into a compact byte slice.
func (v *VisitorSketch) MarshalBinary() []byte {
	if v == nil || (v.dense == nil && len(v.sparse) == 0) {
		return nil
	}
	if v.dense != nil {
		buf := make([]byte, 1+hllRegisters)
		buf[0] = hllModeDense
		copy(buf[1:], v.dense[:])
		return buf
	}
	buf := make([]byte, 0, 1+binary.MaxVarintLen64+len(v.sparse)*8)
	buf = append(buf, hllModeSparse)
	buf = binary.AppendUvarint(buf, uint64(len(v.sparse)))
	for _, h := range v.sparse {
		buf = binary.LittleEndian.AppendUint64(buf, h)
	}
	return buf
}

// UnmarshalBinary decodes VisitorSketch from bytes produced by MarshalBinary.
func (v *VisitorSketch) UnmarshalBinary(data []byte) error {
	*v = VisitorSketch{}
	if len(data) == 0 || data[0] == hllModeEmpty {
		return nil
	}
	switch data[0] {
	case hllModeSparse:
		cnt, n := binary.Uvarint(data[1:])
		if n <= 0 || cnt > hllSparseLimit {
			return fmt.Errorf("invalid sparse visitor sketch count")
		}
		need := 1 + n + int(cnt)*8
		if len(data) < need {
			return fmt.Errorf("truncated sparse visitor sketch")
		}
		v.sparse = make([]uint64, cnt)
		off := 1 + n
		for i := range cnt {
			v.sparse[i] = binary.LittleEndian.Uint64(data[off : off+8])
			off += 8
		}
		return nil
	case hllModeDense:
		if len(data) != 1+hllRegisters {
			return fmt.Errorf("invalid dense visitor sketch length %d", len(data))
		}
		var regs [hllRegisters]uint8
		copy(regs[:], data[1:])
		v.dense = &regs
		return nil
	default:
		return fmt.Errorf("unsupported visitor sketch mode %d", data[0])
	}
}

func addHLLRegister(regs *[hllRegisters]uint8, h uint64) {
	idx := h >> (64 - hllPrecision)
	// Shift out precision bits and place a sentinel 1-bit at bit (hllPrecision-1)
	// so LeadingZeros64 is bounded to [0, 64-hllPrecision].
	w := (h << hllPrecision) | (uint64(1) << (hllPrecision - 1))
	//nolint:gosec // G115: bits.LeadingZeros64 is bounded to [0, 64]
	rho := uint8(bits.LeadingZeros64(w)) + 1
	if rho > regs[idx] {
		regs[idx] = rho
	}
}

// mixHash64 hashes s with FNV-1a 64-bit followed by a SplitMix64 avalanche finalizer
// so even short synthetic visitor IDs have uniform bit distribution for HLL.
func mixHash64(s string) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	var h uint64 = offset64
	for i := range len(s) {
		h ^= uint64(s[i])
		h *= prime64
	}
	h ^= h >> 30
	h *= 0xbf58476d1ce4e5b9
	h ^= h >> 27
	h *= 0x94d049bb133111eb
	h ^= h >> 31
	return h
}
