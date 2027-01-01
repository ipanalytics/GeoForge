package rirstats

import (
	"bufio"
	"encoding/binary"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

type v4Range struct {
	start uint32
	end   uint32
	cc    string
}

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

type v6Range struct {
	start u128
	end   u128
	bits  int
	cc    string
}

type Index struct {
	v4      []v4Range
	v6      []v6Range
	maxEnd6 []u128
}

func LoadDir(dir string) (*Index, error) {
	files, err := filepath.Glob(filepath.Join(dir, "delegated-*-extended-latest"))
	if err != nil {
		return nil, err
	}
	idx := &Index{}
	for _, path := range files {
		if err := idx.loadFile(path); err != nil {
			return nil, err
		}
	}
	sort.Slice(idx.v4, func(i, j int) bool {
		return idx.v4[i].start < idx.v4[j].start
	})
	sort.Slice(idx.v6, func(i, j int) bool {
		if c := u128Cmp(idx.v6[i].start, idx.v6[j].start); c != 0 {
			return c < 0
		}
		return idx.v6[i].bits > idx.v6[j].bits
	})
	idx.maxEnd6 = make([]u128, len(idx.v6))
	var curMax u128
	for i := range idx.v6 {
		if u128Cmp(idx.v6[i].end, curMax) > 0 {
			curMax = idx.v6[i].end
		}
		idx.maxEnd6[i] = curMax
	}
	return idx, nil
}

func (idx *Index) Loaded() bool {
	return idx != nil && (len(idx.v4) > 0 || len(idx.v6) > 0)
}

func (idx *Index) Country(addr netip.Addr) string {
	if idx == nil || !addr.IsValid() {
		return ""
	}
	if !addr.Is4() {
		if len(idx.v6) == 0 {
			return ""
		}
		n := u128FromAddr6(addr)
		i := sort.Search(len(idx.v6), func(i int) bool {
			return u128Cmp(idx.v6[i].start, n) > 0
		})
		bestBits := -1
		var bestCC string
		for j := i - 1; j >= 0; j-- {
			if u128Cmp(idx.maxEnd6[j], n) < 0 {
				break
			}
			r := idx.v6[j]
			if u128Cmp(n, r.start) >= 0 && u128Cmp(n, r.end) <= 0 && r.bits > bestBits {
				bestBits = r.bits
				bestCC = r.cc
			}
		}
		return bestCC
	}
	ip := addr.As4()
	n := binary.BigEndian.Uint32(ip[:])
	i := sort.Search(len(idx.v4), func(i int) bool {
		return idx.v4[i].start > n
	})
	if i == 0 {
		return ""
	}
	r := idx.v4[i-1]
	if n >= r.start && n <= r.end {
		return r.cc
	}
	return ""
}

func (idx *Index) loadFile(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1024*1024), 1024*1024)
	for sc.Scan() {
		line := sc.Text()
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		p := strings.Split(line, "|")
		if len(p) < 7 || (p[2] != "ipv4" && p[2] != "ipv6") {
			continue
		}
		cc := strings.ToUpper(strings.TrimSpace(p[1]))
		if len(cc) != 2 || cc == "ZZ" {
			continue
		}
		start, err := netip.ParseAddr(p[3])
		if err != nil {
			continue
		}
		if p[2] == "ipv4" && start.Is4() {
			count, err := strconv.ParseUint(p[4], 10, 32)
			if err != nil || count == 0 {
				continue
			}
			b := start.As4()
			startN := binary.BigEndian.Uint32(b[:])
			endN := startN + uint32(count) - 1
			idx.v4 = append(idx.v4, v4Range{start: startN, end: endN, cc: cc})
		} else if p[2] == "ipv6" && start.Is6() {
			bits, err := strconv.Atoi(p[4])
			if err != nil || bits < 0 || bits > 128 {
				continue
			}
			pfx := netip.PrefixFrom(start, bits).Masked()
			s6, e6 := bounds6(pfx)
			idx.v6 = append(idx.v6, v6Range{
				start: s6,
				end:   e6,
				bits:  bits,
				cc:    cc,
			})
		}
	}
	return sc.Err()
}
