// Package mmdb implements a minimal, dependency-free reader for the MaxMind
// DB binary format (.mmdb files, e.g. GeoLite2-Country.mmdb / GeoLite2-City.mmdb).
//
// It supports only what the collector needs: an IP -> country ISO-code lookup
// from the `country.iso_code` path of the record. The whole file is read into
// memory once (GeoLite2-Country is ~8 MB, City ~70 MB) and lookups are pure
// pointer walks, so no network access is ever required at runtime.
//
// Format spec: https://maxmind.github.io/MaxMind-DB/ (v2.0)
package mmdb

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"os"
)

const metadataMarker = "\xab\xcd\xefMaxMind.com"

var (
	// ErrNotFound is returned when the database has no record for the IP.
	ErrNotFound = errors.New("mmdb: no record for this IP address")
	// ErrNoCountry is returned when a record exists but has no country ISO code
	// (e.g. anonymous proxies or satellite providers in GeoLite2).
	ErrNoCountry = errors.New("mmdb: record has no country ISO code")
)

// Reader is a handle on an open .mmdb file.
type Reader struct {
	buf          []byte
	nodeCount    uint32
	recordBits   uint32 // 24, 28 or 32
	ipVersion    uint32 // 4 or 6
	treeSize     int    // bytes of the search tree
	dataStart    int    // treeSize + 16 (16-byte separator)
	databaseType string
}

// Open reads and parses the metadata of the database at path.
func Open(path string) (*Reader, error) {
	buf, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(buf)
}

// Parse builds a Reader over an in-memory database image.
func Parse(buf []byte) (*Reader, error) {
	// The metadata section starts right after the LAST occurrence of the
	// 14-byte marker and is itself a normal data record (a map).
	idx := lastIndexOf([]byte(buf), []byte(metadataMarker))
	if idx < 0 {
		return nil, errors.New("mmdb: metadata marker not found (not an .mmdb file?)")
	}
	metaStart := idx + len(metadataMarker)

	dec := &decoder{buf: buf, base: metaStart}
	meta, err := dec.decode(metaStart)
	if err != nil {
		return nil, fmt.Errorf("mmdb: decoding metadata: %w", err)
	}
	metaMap, ok := meta.(map[string]any)
	if !ok {
		return nil, errors.New("mmdb: metadata is not a map")
	}

	nodeCount := uint32(getUint(metaMap, "node_count"))
	recordBits := uint32(getUint(metaMap, "record_size"))
	ipVersion := uint32(getUint(metaMap, "ip_version"))
	if recordBits != 24 && recordBits != 28 && recordBits != 32 {
		return nil, fmt.Errorf("mmdb: unsupported record_size %d", recordBits)
	}
	if nodeCount == 0 {
		return nil, errors.New("mmdb: empty database (node_count == 0)")
	}

	treeSize := int(nodeCount) * int(recordBits*2/8)
	if treeSize+16 > idx {
		return nil, fmt.Errorf("mmdb: search tree (%d bytes) exceeds file size", treeSize)
	}
	return &Reader{
		buf:          buf,
		nodeCount:    nodeCount,
		recordBits:   recordBits,
		ipVersion:    ipVersion,
		treeSize:     treeSize,
		dataStart:    treeSize + 16,
		databaseType: getString(metaMap, "database_type"),
	}, nil
}

// DatabaseType returns the metadata database_type string,
// e.g. "GeoLite2-Country" or "GeoLite2-City".
func (r *Reader) DatabaseType() string { return r.databaseType }

// Lookup returns the full data record for ip, or ErrNotFound.
func (r *Reader) Lookup(ip netip.Addr) (any, error) {
	rec, _, err := r.lookup(ip)
	return rec, err
}

// lookup walks the tree and returns the record plus its data-section offset.
func (r *Reader) lookup(ip netip.Addr) (any, int, error) {
	if !ip.IsValid() {
		return nil, 0, ErrNotFound
	}
	ip = ip.Unmap()

	// Build the 128-bit search path.
	var bits [128]bool
	n := 0
	if r.ipVersion == 4 {
		if !ip.Is4() {
			return nil, 0, ErrNotFound
		}
		b4 := ip.As4()
		for _, b := range b4 {
			for i := 7; i >= 0; i-- {
				bits[n] = b&(1<<uint(i)) != 0
				n++
			}
		}
	} else {
		b16 := ip.As16()
		if ip.Is4() {
			// IPv4 (incl. unmapped ::ffff:x.x.x.x): 96 zero bits followed by
			// the 32 IPv4 bits (the ::/96 branch), not the ::ffff:0:0/96 alias.
			b4 := ip.As4()
			for i := 0; i < 96; i++ {
				bits[n] = false
				n++
			}
			for _, b := range b4 {
				for i := 7; i >= 0; i-- {
					bits[n] = b&(1<<uint(i)) != 0
					n++
				}
			}
		} else {
			for _, b := range b16 {
				for i := 7; i >= 0; i-- {
					bits[n] = b&(1<<uint(i)) != 0
					n++
				}
			}
		}
	}

	node := uint32(0)
	for i := 0; i < n; i++ {
		if node >= r.nodeCount {
			return nil, 0, ErrNotFound // reached an empty branch before the data
		}
		rec := r.record(node, bits[i])
		if rec == r.nodeCount {
			return nil, 0, ErrNotFound
		}
		if rec > r.nodeCount {
			// Record values are relative to the end of the search tree:
			// rec == nodeCount      -> no data
			// rec - nodeCount < 16  -> the 16-byte separator, invalid
			// otherwise the data offset, relative to the data section start
			rel := int(rec - r.nodeCount)
			if rel < 16 {
				return nil, 0, ErrNotFound
			}
			off := rel - 16
			v, err := r.decodeAt(r.dataStart + off)
			if err != nil {
				return nil, 0, err
			}
			return v, r.dataStart + off, nil
		}
		node = rec
	}
	return nil, 0, ErrNotFound
}

// LookupCountry returns the two-letter ISO-3166 country code for ip
// (see Lookup for how IPv4-in-IPv6 trees are handled).
func (r *Reader) LookupCountry(ip netip.Addr) (string, error) {
	_, off, err := r.lookup(ip)
	if err != nil {
		return "", err
	}
	return r.countryCode(off)
}

// record reads the left (bit==false) or right (bit==true) record of node i.
func (r *Reader) record(node uint32, bit bool) uint32 {
	off := int(node) * int(r.recordBits*2/8)
	buf := r.buf
	var shift int
	if bit {
		shift = int(r.recordBits) / 8 // second record starts after the first
	}
	switch r.recordBits {
	case 24:
		b := buf[off+shift : off+shift+3]
		return uint32(b[0])<<16 | uint32(b[1])<<8 | uint32(b[2])
	case 28:
		if bit {
			// bytes 3 (low nibble) + 4..6
			return uint32(buf[off+3]&0x0f)<<24 |
				uint32(buf[off+4])<<16 | uint32(buf[off+5])<<8 | uint32(buf[off+6])
		}
		// bytes 0..2 + high nibble of byte 3
		return uint32(buf[off+3]&0xf0)<<20 |
			uint32(buf[off])<<16 | uint32(buf[off+1])<<8 | uint32(buf[off+2])
	default: // 32
		b := buf[off+shift : off+shift+4]
		return binary.BigEndian.Uint32(b)
	}
}

// countryCode walks a data record and extracts country.iso_code without
// materialising sibling fields.
func (r *Reader) countryCode(dataOffset int) (string, error) {
	v, err := r.lookupPath(dataOffset, "country", "iso_code")
	if err != nil && err != ErrNoCountry {
		return "", err
	}
	if s, ok := v.(string); ok && s != "" {
		return s, nil
	}
	// GeoLite2-City keeps country.iso_code too, but fall back to the
	// registered_country used for anonymously-proxied ranges.
	if v2, err2 := r.lookupPath(dataOffset, "registered_country", "iso_code"); err2 == nil {
		if s, ok := v2.(string); ok && s != "" {
			return s, nil
		}
	}
	return "", ErrNoCountry
}

// lookupPath descends nested maps following keys, resolving pointers on the way.
func (r *Reader) lookupPath(offset int, keys ...string) (any, error) {
	v, err := r.decodeAt(offset)
	if err != nil {
		return nil, err
	}
	for _, key := range keys {
		m, ok := v.(map[string]any)
		if !ok {
			return nil, ErrNoCountry
		}
		v, ok = m[key]
		if !ok {
			return nil, ErrNoCountry
		}
	}
	return v, nil
}

// decodeAt decodes the record at an absolute file offset.
func (r *Reader) decodeAt(offset int) (any, error) {
	dec := &decoder{buf: r.buf, base: r.dataStart}
	return dec.decode(offset)
}

// ---------------------------------------------------------------- decoder ---

type decoder struct {
	buf     []byte
	base    int // pointer offsets are relative to this
	lastLen int // bytes consumed by the record last decoded
}

func (d *decoder) decode(offset int) (any, error) {
	d.lastLen = 0
	if offset < 0 || offset >= len(d.buf) {
		return nil, fmt.Errorf("mmdb: offset %d out of range", offset)
	}
	ctrl := d.buf[offset]
	ctype := int(ctrl >> 5)
	size := int(ctrl & 0x1f)
	pos := offset + 1

	if ctype == 1 { // pointer
		psize := size >> 3 // 0..3
		var value int
		switch psize {
		case 0:
			if pos+1 > len(d.buf) {
				return nil, errors.New("mmdb: truncated pointer")
			}
			value = (size&0x7)<<8 | int(d.buf[pos])
			pos += 1
		case 1:
			if pos+2 > len(d.buf) {
				return nil, errors.New("mmdb: truncated pointer")
			}
			value = (size&0x7)<<16 | int(d.buf[pos])<<8 | int(d.buf[pos+1])
			value += 2048
			pos += 2
		case 2:
			if pos+3 > len(d.buf) {
				return nil, errors.New("mmdb: truncated pointer")
			}
			value = (size&0x7)<<24 | int(d.buf[pos])<<16 | int(d.buf[pos+1])<<8 | int(d.buf[pos+2])
			value += 526336
			pos += 3
		default:
			if pos+4 > len(d.buf) {
				return nil, errors.New("mmdb: truncated pointer")
			}
			value = int(binary.BigEndian.Uint32(d.buf[pos : pos+4]))
			pos += 4
		}
		d.lastLen = pos - offset
		v, err := d.decode(d.base + value)
		d.lastLen = pos - offset // the recursive call clobbers it
		return v, err
	}

	if ctype == 0 { // extended type in the next byte
		if pos >= len(d.buf) {
			return nil, errors.New("mmdb: truncated extended type")
		}
		ctype = int(d.buf[pos]) + 7
		pos++
	}

	// Sizes 29..31 encode "size - constant" in extra bytes.
	switch size {
	case 29:
		if pos+1 > len(d.buf) {
			return nil, errors.New("mmdb: truncated size")
		}
		size = 29 + int(d.buf[pos])
		pos++
	case 30:
		if pos+2 > len(d.buf) {
			return nil, errors.New("mmdb: truncated size")
		}
		size = 285 + int(d.buf[pos])<<8 + int(d.buf[pos+1])
		pos += 2
	case 31:
		if pos+3 > len(d.buf) {
			return nil, errors.New("mmdb: truncated size")
		}
		size = 65821 + int(d.buf[pos])<<16 + int(d.buf[pos+1])<<8 + int(d.buf[pos+2])
		pos += 3
	}

	need := func(n int) error {
		if pos+n > len(d.buf) {
			return fmt.Errorf("mmdb: truncated data (need %d bytes at %d)", n, pos)
		}
		return nil
	}

	switch ctype {
	case 2: // UTF-8 string
		if err := need(size); err != nil {
			return "", err
		}
		s := string(d.buf[pos : pos+size])
		d.lastLen = pos + size - offset
		return s, nil
	case 3: // double
		if err := need(8); err != nil {
			return nil, err
		}
		d.lastLen = pos + 8 - offset
		return math.Float64frombits(binary.BigEndian.Uint64(d.buf[pos : pos+8])), nil
	case 4: // bytes
		if err := need(size); err != nil {
			return nil, err
		}
		out := make([]byte, size)
		copy(out, d.buf[pos:pos+size])
		d.lastLen = pos + size - offset
		return out, nil
	case 5: // uint16
		return d.readUint(pos, size, offset)
	case 6: // uint32
		return d.readUint(pos, size, offset)
	case 7: // map
		out := make(map[string]any, size)
		for i := 0; i < size; i++ {
			k, err := d.decode(pos)
			if err != nil {
				return nil, err
			}
			pos += d.lastLen
			v, err := d.decode(pos)
			if err != nil {
				return nil, err
			}
			pos += d.lastLen
			out[toString(k)] = v
		}
		d.lastLen = pos - offset
		return out, nil
	case 8: // int32 (signed)
		if err := need(size); err != nil {
			return nil, err
		}
		var v int32
		for _, b := range d.buf[pos : pos+size] {
			v = v<<8 | int32(b)
		}
		d.lastLen = pos + size - offset
		return int(v), nil
	case 9: // uint64
		return d.readUint(pos, size, offset)
	case 10: // uint128
		return d.readUint(pos, size, offset)
	case 11: // array
		out := make([]any, 0, size)
		for i := 0; i < size; i++ {
			v, err := d.decode(pos)
			if err != nil {
				return nil, err
			}
			pos += d.lastLen
			out = append(out, v)
		}
		d.lastLen = pos - offset
		return out, nil
	case 14: // boolean: value stored in the size field, no payload
		d.lastLen = pos - offset
		return size != 0, nil
	case 15: // float
		if err := need(4); err != nil {
			return nil, err
		}
		d.lastLen = pos + 4 - offset
		return float32(math.Float32frombits(binary.BigEndian.Uint32(d.buf[pos : pos+4]))), nil
	default:
		return nil, fmt.Errorf("mmdb: unsupported data type %d", ctype)
	}
}

// readUint decodes a big-endian unsigned integer of `size` bytes; the third
// parameter is the record start offset, needed to report the consumed length.
func (d *decoder) readUint(pos, size, offset int) (uint64, error) {
	if size > 16 || pos+size > len(d.buf) {
		return 0, errors.New("mmdb: bad uint size")
	}
	var v uint64
	for _, b := range d.buf[pos : pos+size] {
		v = v<<8 | uint64(b)
	}
	d.lastLen = pos + size - offset
	return v, nil
}

func getUint(m map[string]any, key string) uint64 {
	if v, ok := m[key].(uint64); ok {
		return v
	}
	if v, ok := m[key].(int); ok {
		return uint64(v)
	}
	return 0
}

func getString(m map[string]any, key string) string {
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

func toString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

func lastIndexOf(haystack, needle []byte) int {
	for i := len(haystack) - len(needle); i >= 0; i-- {
		if string(haystack[i:i+len(needle)]) == string(needle) {
			return i
		}
	}
	return -1
}
