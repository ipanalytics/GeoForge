package geofeed

import (
	"encoding/binary"
	"encoding/csv"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"go4.org/netipx"
)

const defaultMaxIPv4Bits = 24

type u128 struct {
	hi uint64
	lo uint64
}

func u128FromAddr6(addr netip.Addr) u128 {
	b := addr.As16()
	return u128{
		hi: binary.BigEndian.Uint64(b[0:8]),
		lo: binary.BigEndian.Uint64(b[8:16]),
	}
}

func u128Cmp(a, b u128) int {
	if a.hi < b.hi {
		return -1
	}
	if a.hi > b.hi {
		return 1
	}
	if a.lo < b.lo {
		return -1
	}
	if a.lo > b.lo {
		return 1
	}
	return 0
}

func u128Max(a, b u128) u128 {
	if u128Cmp(a, b) >= 0 {
		return a
	}
	return b
}

func bounds6(p netip.Prefix) (u128, u128) {
	p = p.Masked()
	start := u128FromAddr6(p.Addr())
	hostBits := 128 - p.Bits()
	if hostBits <= 0 {
		return start, start
	}
	if hostBits >= 128 {
		return u128{}, u128{hi: ^uint64(0), lo: ^uint64(0)}
	}
	if hostBits <= 64 {
		maskLo := (^uint64(0)) >> (64 - hostBits)
		return start, u128{hi: start.hi, lo: start.lo | maskLo}
	}
	maskHi := (^uint64(0)) >> (128 - hostBits)
	return start, u128{hi: start.hi | maskHi, lo: ^uint64(0)}
}

type Entry struct {
	Prefix   netip.Prefix
	Country  string
	State    string
	City     string
	Postal   string
	Verified bool // true for RIR-validated or first-party operator geofeeds
	start    uint32
	end      uint32
	start6   u128
	end6     u128
}

type Index struct {
	v4      []Entry
	maxEnd  []uint32 // prefix maximum of v4[0..i].end for O(log N) early exit
	v6      []Entry
	maxEnd6 []u128 // prefix maximum of v6[0..i].end6 for O(log N) early exit
}

func LoadDir(dir string) (*Index, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.csv"))
	if err != nil {
		return nil, err
	}
	idx := &Index{}
	for _, path := range files {
		if err := idx.loadFile(path); err != nil {
			return nil, err
		}
	}
	idx.finalize()
	return idx, nil
}

// LoadFile loads a single RFC 8805 CSV file into a ready-to-query Index.
func LoadFile(path string) (*Index, error) {
	idx := &Index{}
	if err := idx.loadFile(path); err != nil {
		return nil, err
	}
	idx.finalize()
	return idx, nil
}

func (idx *Index) finalize() {
	sort.Slice(idx.v4, func(i, j int) bool {
		if idx.v4[i].start != idx.v4[j].start {
			return idx.v4[i].start < idx.v4[j].start
		}
		return idx.v4[i].Prefix.Bits() > idx.v4[j].Prefix.Bits()
	})
	idx.maxEnd = make([]uint32, len(idx.v4))
	var curMax uint32
	for i := range idx.v4 {
		if idx.v4[i].end > curMax {
			curMax = idx.v4[i].end
		}
		idx.maxEnd[i] = curMax
	}
	sort.Slice(idx.v6, func(i, j int) bool {
		if c := u128Cmp(idx.v6[i].start6, idx.v6[j].start6); c != 0 {
			return c < 0
		}
		return idx.v6[i].Prefix.Bits() > idx.v6[j].Prefix.Bits()
	})
	idx.maxEnd6 = make([]u128, len(idx.v6))
	var curMax6 u128
	for i := range idx.v6 {
		curMax6 = u128Max(curMax6, idx.v6[i].end6)
		idx.maxEnd6[i] = curMax6
	}
}

func (idx *Index) Loaded() bool {
	return idx != nil && (len(idx.v4) > 0 || len(idx.v6) > 0)
}

// Lookup returns the most-specific geofeed Entry that fully covers `prefix`
// (i.e. e.Prefix.Bits() <= prefix.Bits() and e.Prefix covers prefix's address
// range). Runs in O(log N) for both IPv4 and IPv6.
func (idx *Index) Lookup(prefix netip.Prefix) *Entry {
	if idx == nil || !prefix.IsValid() {
		return nil
	}
	prefix = prefix.Masked()
	if !prefix.Addr().Is4() {
		if len(idx.v6) == 0 {
			return nil
		}
		pStart, pEnd := bounds6(prefix)
		pBits := prefix.Bits()
		i := sort.Search(len(idx.v6), func(i int) bool {
			return u128Cmp(idx.v6[i].start6, pStart) > 0
		})
		var best *Entry
		for j := i - 1; j >= 0; j-- {
			if u128Cmp(idx.maxEnd6[j], pEnd) < 0 {
				break
			}
			e := &idx.v6[j]
			if e.Prefix.Bits() <= pBits && u128Cmp(pStart, e.start6) >= 0 && u128Cmp(pEnd, e.end6) <= 0 {
				if best == nil || e.Prefix.Bits() > best.Prefix.Bits() ||
					(e.Prefix.Bits() == best.Prefix.Bits() && e.Verified && !best.Verified) {
					best = e
				}
			}
		}
		return best
	}
	if len(idx.v4) == 0 {
		return nil
	}
	pStart, pEnd := bounds4(prefix)
	pBits := prefix.Bits()
	i := sort.Search(len(idx.v4), func(i int) bool {
		return idx.v4[i].start > pStart
	})
	var best *Entry
	for j := i - 1; j >= 0; j-- {
		if idx.maxEnd[j] < pEnd {
			break
		}
		e := &idx.v4[j]
		if e.Prefix.Bits() <= pBits && pStart >= e.start && pEnd <= e.end {
			if best == nil || e.Prefix.Bits() > best.Prefix.Bits() ||
				(e.Prefix.Bits() == best.Prefix.Bits() && e.Verified && !best.Verified) {
				best = e
			}
		}
	}
	return best
}

// SplitPrefix splits `prefix` along the boundaries of any strictly more-specific
// geofeed entries contained within it, returning disjoint, sorted sub-prefixes
// covering the exact same IP space. If no more-specific geofeed entry falls
// inside `prefix`, it returns []netip.Prefix{prefix} directly.
func (idx *Index) SplitPrefix(prefix netip.Prefix) []netip.Prefix {
	if idx == nil || len(idx.v4) == 0 || !prefix.Addr().Is4() {
		return []netip.Prefix{prefix}
	}
	prefix = prefix.Masked()
	pStart, pEnd := bounds4(prefix)
	pBits := prefix.Bits()

	first := sort.Search(len(idx.v4), func(i int) bool {
		return idx.v4[i].start >= pStart
	})
	var points []uint64
	for i := first; i < len(idx.v4) && idx.v4[i].start <= pEnd; i++ {
		e := idx.v4[i]
		if e.Prefix.Bits() <= pBits || e.end > pEnd {
			continue
		}
		if points == nil {
			points = make([]uint64, 0, 8)
			points = append(points, uint64(pStart), uint64(pEnd)+1)
		}
		points = append(points, uint64(e.start), uint64(e.end)+1)
	}
	if len(points) == 0 {
		return []netip.Prefix{prefix}
	}

	sort.Slice(points, func(i, j int) bool { return points[i] < points[j] })
	uniq := points[:0]
	for _, pt := range points {
		if len(uniq) == 0 || uniq[len(uniq)-1] != pt {
			uniq = append(uniq, pt)
		}
	}

	out := make([]netip.Prefix, 0, len(uniq))
	for i := 0; i+1 < len(uniq); i++ {
		from := uint32ToAddr4(uint32(uniq[i]))
		to := uint32ToAddr4(uint32(uniq[i+1] - 1))
		out = append(out, netipx.IPRangeFrom(from, to).Prefixes()...)
	}
	return out
}

func uint32ToAddr4(v uint32) netip.Addr {
	return netip.AddrFrom4([4]byte{
		byte(v >> 24),
		byte(v >> 16),
		byte(v >> 8),
		byte(v),
	})
}

func isVerifiedFeedFile(path string) bool {
	base := strings.ToLower(filepath.Base(path))
	// Public opt-in community feeds get Tier 2; RIR-validated & first-party
	// operator feeds get Tier 1 (Verified=true).
	if strings.Contains(base, "opengeofeed") || strings.Contains(base, "public") || strings.Contains(base, "community") {
		return false
	}
	return true
}

func (idx *Index) loadFile(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	verified := isVerifiedFeedFile(path)
	r := csv.NewReader(f)
	r.FieldsPerRecord = -1
	r.TrimLeadingSpace = true
	for {
		rec, err := r.Read()
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		if len(rec) == 0 || strings.HasPrefix(strings.TrimSpace(rec[0]), "#") {
			continue
		}
		if len(rec) < 4 {
			continue
		}
		pfx, err := netip.ParsePrefix(strings.TrimSpace(rec[0]))
		if err != nil {
			continue
		}
		pfx = pfx.Masked()
		postal := ""
		if len(rec) >= 5 {
			postal = strings.TrimSpace(rec[4])
		}
		if pfx.Addr().Is4() {
			if pfx.Bits() > maxIPv4Bits() {
				continue
			}
			start, end := bounds4(pfx)
			idx.v4 = append(idx.v4, Entry{
				Prefix:   pfx,
				Country:  strings.ToUpper(strings.TrimSpace(rec[1])),
				State:    strings.TrimSpace(rec[2]),
				City:     strings.TrimSpace(rec[3]),
				Postal:   postal,
				Verified: verified,
				start:    start,
				end:      end,
			})
		} else if pfx.Bits() <= 64 {
			s6, e6 := bounds6(pfx)
			idx.v6 = append(idx.v6, Entry{
				Prefix:   pfx,
				Country:  strings.ToUpper(strings.TrimSpace(rec[1])),
				State:    strings.TrimSpace(rec[2]),
				City:     strings.TrimSpace(rec[3]),
				Postal:   postal,
				Verified: verified,
				start6:   s6,
				end6:     e6,
			})
		}
	}
}

func maxIPv4Bits() int {
	raw := strings.TrimSpace(os.Getenv("GEOFEED_MAX_IPV4_BITS"))
	if raw == "" {
		return defaultMaxIPv4Bits
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 || n > 32 {
		return defaultMaxIPv4Bits
	}
	return n
}

func bounds4(p netip.Prefix) (uint32, uint32) {
	ip := p.Addr().As4()
	start := binary.BigEndian.Uint32(ip[:])
	hostBits := 32 - p.Bits()
	if hostBits <= 0 {
		return start, start
	}
	return start, start | ((uint32(1) << hostBits) - 1)
}
