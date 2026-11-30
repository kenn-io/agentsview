package db

import (
	"math/bits"
	"runtime"
	"slices"
	"strings"
	"sync"
)

const (
	// trigramSuperNode is the virtual balancing vertex in the 128x128 ASCII
	// bigram De Bruijn graph (vertices 0..16383 represent folded 2-byte prefixes).
	trigramSuperNode uint16 = 16384

	// trigramTrailSeparator separates disconnected trails and non-ASCII trigrams.
	// Using two 0x01 bytes keeps middle bridge trigrams in at most 2*128 keys
	// (x\x01\x01 and \x01\x01y) rather than 128*128 (x\x01y), which reduces FTS5
	// hash table pressure and index size.
	trigramTrailSeparator = "\x01\x01"

	// trigramPackMaxWorkers bounds parallel packing goroutines so memory stays
	// small (each worker holds ~300 KiB of scratch tables).
	trigramPackMaxWorkers = 8
)

type toolSubstringRow struct {
	id      int64
	content string
}

// toolSubstringBuilder holds reusable per-worker trigram packing state across
// batches of a tool substring index build. Callers discard it when the build
// finishes so scratch memory is not retained.
type toolSubstringBuilder struct {
	packers      []*trigramPacker
	raisedConfig [3]bool
}

func newToolSubstringBuilder() *toolSubstringBuilder {
	return &toolSubstringBuilder{}
}

func (b *toolSubstringBuilder) ensurePackers(n int) {
	for len(b.packers) < n {
		b.packers = append(b.packers, newTrigramPacker())
	}
}

// packRows deduplicates trigrams for each row in parallel.
func (b *toolSubstringBuilder) packRows(rows []toolSubstringRow) []string {
	out := make([]string, len(rows))
	if len(rows) == 0 {
		return out
	}
	if len(rows) == 1 {
		b.ensurePackers(1)
		out[0] = b.packers[0].pack(rows[0].content)
		return out
	}
	workers := min(runtime.GOMAXPROCS(0), trigramPackMaxWorkers, len(rows))
	b.ensurePackers(workers)
	jobs := make(chan int, len(rows))
	for i := range rows {
		jobs <- i
	}
	close(jobs)
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := range workers {
		go func(pk *trigramPacker) {
			defer wg.Done()
			for idx := range jobs {
				out[idx] = pk.pack(rows[idx].content)
			}
		}(b.packers[w])
	}
	wg.Wait()
	return out
}

// trigramPacker compresses a document into a shorter string containing every
// 3-character sequence SQLite's FTS5 trigram tokenizer extracts from the input.
//
// Because tool_*_trigram_fts uses detail='none' and content=”, contentless_delete=1,
// FTS5 only records unique (trigram, rowid) membership and never re-tokenizes
// documents on delete. Packing unique ASCII trigrams with Hierholzer's algorithm
// over a super-node-balanced De Bruijn graph eliminates duplicate trigram
// tokenization inside SQLite while minimizing separator overhead.
type trigramPacker struct {
	bitset      []uint64 // 16384 * 2 uint64s = 256 KiB; vertex u=(c0<<7)|c1, bit c2 in 0..127
	inDeg       []uint8  // 16384 bytes
	outDeg      []uint8  // 16384 bytes
	superIn     []uint8  // virtual edges v -> trigramSuperNode
	superOut    []uint16 // virtual edges trigramSuperNode -> u
	seenVert    []uint64 // 16384/64 = 256 uint64s
	active      []uint16 // vertices touched in current document
	stack       []uint16 // Hierholzer DFS stack
	tour        []uint16 // reversed Eulerian tour
	nonASCII    map[string]struct{}
	nonASCIIOut []string
}

func newTrigramPacker() *trigramPacker {
	return &trigramPacker{
		bitset:   make([]uint64, 16384*2),
		inDeg:    make([]uint8, 16384),
		outDeg:   make([]uint8, 16384),
		superIn:  make([]uint8, 16384),
		seenVert: make([]uint64, 16384/64),
		active:   make([]uint16, 0, 4096),
		superOut: make([]uint16, 0, 4096),
		stack:    make([]uint16, 0, 8192),
		tour:     make([]uint16, 0, 65536),
		nonASCII: make(map[string]struct{}),
	}
}

func (p *trigramPacker) markActive(v uint16) {
	w := v >> 6
	m := uint64(1) << (v & 63)
	if p.seenVert[w]&m == 0 {
		p.seenVert[w] |= m
		p.active = append(p.active, v)
	}
}

func (p *trigramPacker) addASCII(b0, b1, b2 byte) bool {
	if b0 >= 'A' && b0 <= 'Z' {
		b0 += 'a' - 'A'
	}
	if b1 >= 'A' && b1 <= 'Z' {
		b1 += 'a' - 'A'
	}
	if b2 >= 'A' && b2 <= 'Z' {
		b2 += 'a' - 'A'
	}
	u := (uint16(b0) << 7) | uint16(b1)
	word := (uint32(u) << 1) | uint32(b2>>6)
	mask := uint64(1) << (b2 & 63)
	if p.bitset[word]&mask != 0 {
		return false
	}
	p.bitset[word] |= mask
	p.markActive(u)
	p.outDeg[u]++
	v := (uint16(b1) << 7) | uint16(b2)
	p.markActive(v)
	p.inDeg[v]++
	return true
}

func (p *trigramPacker) nextEdge(u uint16) (uint16, bool) {
	if u == trigramSuperNode {
		if len(p.superOut) == 0 {
			return 0, false
		}
		v := p.superOut[len(p.superOut)-1]
		p.superOut = p.superOut[:len(p.superOut)-1]
		return v, true
	}
	base := uint32(u) << 1
	if w := p.bitset[base]; w != 0 {
		tz := bits.TrailingZeros64(w)
		p.bitset[base] = w & (w - 1)
		p.outDeg[u]--
		return ((u & 0x7f) << 7) | uint16(tz), true
	}
	if w := p.bitset[base|1]; w != 0 {
		tz := bits.TrailingZeros64(w)
		p.bitset[base|1] = w & (w - 1)
		p.outDeg[u]--
		return ((u & 0x7f) << 7) | uint16(64+tz), true
	}
	if p.superIn[u] > 0 {
		p.superIn[u]--
		return trigramSuperNode, true
	}
	return 0, false
}

// nextTrigramChar returns the byte span of the first character SQLite's
// fts5TriTokenize reads at or after i. Like FTS5_READ_UTF8, a byte at or above
// 0xC0 takes every continuation byte after it and any other byte stands alone,
// so a stray continuation byte is its own character. NUL bytes are skipped.
func nextTrigramChar(s string, i int) (start, end int, ok bool) {
	n := len(s)
	for i < n && s[i] == 0 {
		i++
	}
	if i >= n {
		return n, n, false
	}
	end = i + 1
	if s[i] >= 0xc0 {
		for end < n && s[end]&0xc0 == 0x80 {
			end++
		}
	}
	return i, end, true
}

// pack returns a string containing every trigram of s under SQLite FTS5's
// trigram tokenizer, or s itself if packing does not shrink it by at least 25%.
func (p *trigramPacker) pack(s string) string {
	n := len(s)
	if n < 3 {
		return s
	}
	p.active = p.active[:0]
	p.superOut = p.superOut[:0]
	if len(p.nonASCII) > 0 {
		clear(p.nonASCII)
	}
	// The entries slice earlier rows; clear them so a reused packer does not
	// keep those multi-megabyte strings alive.
	clear(p.nonASCIIOut)
	p.nonASCIIOut = p.nonASCIIOut[:0]

	uniqueASCII := 0
	uniqueNonASCII := 0
	i := 0
	for i < n {
		b0 := s[i]
		if b0 == 0 {
			i++
			continue
		}
		if b0 < 0x80 && i+2 < n {
			b1 := s[i+1]
			b2 := s[i+2]
			if b1 > 0 && b1 < 0x80 && b2 > 0 && b2 < 0x80 {
				if p.addASCII(b0, b1, b2) {
					uniqueASCII++
				}
				i++
				continue
			}
		}
		// Slow path: non-ASCII, NUL in the next two bytes, or end of string.
		start0, end0, ok := nextTrigramChar(s, i)
		if !ok {
			break
		}
		start1, end1, ok := nextTrigramChar(s, end0)
		if !ok {
			break
		}
		start2, end2, ok := nextTrigramChar(s, end1)
		if !ok {
			break
		}
		if s[start0] < 0x80 && s[start1] < 0x80 && s[start2] < 0x80 {
			if p.addASCII(s[start0], s[start1], s[start2]) {
				uniqueASCII++
			}
			i = end0
			continue
		}
		// Copy the input bytes, NULs included, so SQLite decodes and folds the
		// packed trigram exactly as it decodes the original text.
		slice := s[start0:end2]
		if _, seen := p.nonASCII[slice]; !seen {
			p.nonASCII[slice] = struct{}{}
			p.nonASCIIOut = append(p.nonASCIIOut, slice)
			uniqueNonASCII++
		}
		i = end0
	}

	if uniqueASCII == 0 && uniqueNonASCII == 0 {
		return ""
	}

	for _, v := range p.active {
		if p.outDeg[v] > p.inDeg[v] {
			for range p.outDeg[v] - p.inDeg[v] {
				p.superOut = append(p.superOut, v)
			}
		} else if p.inDeg[v] > p.outDeg[v] {
			p.superIn[v] = p.inDeg[v] - p.outDeg[v]
		}
	}

	var out strings.Builder
	out.Grow(uniqueASCII + len(p.superOut)*(2+len(trigramTrailSeparator)) + uniqueNonASCII*6 + 64)

	emitTour := func(start uint16) {
		p.stack = p.stack[:0]
		p.tour = p.tour[:0]
		p.stack = append(p.stack, start)
		for len(p.stack) > 0 {
			u := p.stack[len(p.stack)-1]
			if v, ok := p.nextEdge(u); ok {
				p.stack = append(p.stack, v)
			} else {
				p.stack = p.stack[:len(p.stack)-1]
				p.tour = append(p.tour, u)
			}
		}
		inTrail := false
		for k, v := range slices.Backward(p.tour) {

			if v == trigramSuperNode {
				inTrail = false
				continue
			}
			if !inTrail {
				if k == 0 || p.tour[k-1] == trigramSuperNode {
					continue
				}
				if out.Len() > 0 {
					out.WriteString(trigramTrailSeparator)
				}
				out.WriteByte(byte(v >> 7))
				out.WriteByte(byte(v & 0x7f))
				inTrail = true
			} else {
				out.WriteByte(byte(v & 0x7f))
			}
		}
	}

	for len(p.superOut) > 0 {
		emitTour(trigramSuperNode)
	}
	for _, u := range p.active {
		for p.outDeg[u] > 0 {
			emitTour(u)
		}
	}
	// Reset remaining touched arrays (bitset, outDeg, superIn, and superOut are
	// already empty once every edge has been traversed).
	for _, v := range p.active {
		p.inDeg[v] = 0
		p.seenVert[v>>6] = 0
	}

	for _, sl := range p.nonASCIIOut {
		if out.Len() > 0 {
			out.WriteString(trigramTrailSeparator)
		}
		out.WriteString(sl)
	}

	res := out.String()
	if len(res) >= n*3/4 {
		return s
	}
	return res
}
