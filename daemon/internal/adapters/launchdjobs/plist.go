package launchdjobs

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
)

// A property list decodes to these Go values: a dictionary to map[string]any, an array to []any, a string to string,
// an integer to int64, a real to float64, a Boolean to bool, a date to time.Time, and data to []byte. launchd reads
// both of the formats macOS writes, XML and binary, and so does decodePlist; the older text format is not read.

// maxDepth is the deepest nesting of arrays and dictionaries decodePlist accepts, far beyond any job definition, so a
// crafted file cannot exhaust the stack.
const maxDepth = 64

var errNotPlist = errors.New("not a property list in XML or binary format")

// plistTag is the start tag of <plist>, with whatever attributes it has.
var plistTag = regexp.MustCompile(`<plist(?:\s[^>]*)?>`)

// decodePlist decodes a property list in XML or binary format.
func decodePlist(data []byte) (any, error) {
	if bytes.HasPrefix(data, []byte("bplist00")) {
		return decodeBinary(data)
	}
	trimmed := bytes.TrimLeft(bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf}), " \t\r\n")
	if bytes.HasPrefix(trimmed, []byte("<")) {
		return decodeXML(data)
	}
	return nil, errNotPlist
}

// decodeXML decodes an XML property list: one value inside <plist>.
func decodeXML(data []byte) (any, error) {
	// Some definitions macOS ships leave the attributes of <plist> unquoted, as in <plist version=1.0>, which macOS's own
	// reader accepts and encoding/xml does not, even when not strict. No element of a property list needs an attribute,
	// so the first <plist> tag loses its own.
	if loc := plistTag.FindIndex(data); loc != nil {
		data = slices.Concat(data[:loc[0]], []byte("<plist>"), data[loc[1]:])
	}
	d := xml.NewDecoder(bytes.NewReader(data))
	d.Strict = true
	for {
		tok, err := d.Token()
		if err != nil {
			if err == io.EOF {
				return nil, errors.New("no <plist> element")
			}
			return nil, err
		}
		start, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		if start.Name.Local != "plist" {
			return nil, fmt.Errorf("root element <%s>, want <plist>", start.Name.Local)
		}
		v, end, err := nextXMLValue(d, 0)
		if err != nil {
			return nil, err
		}
		if end {
			return nil, errors.New("empty <plist>")
		}
		return v, nil
	}
}

// nextXMLValue reads the next value element, skipping the text between elements. end is true when the enclosing
// element closes instead.
func nextXMLValue(d *xml.Decoder, depth int) (v any, end bool, err error) {
	if depth > maxDepth {
		return nil, false, errors.New("nested too deep")
	}
	for {
		tok, err := d.Token()
		if err != nil {
			return nil, false, unexpectedEOF(err)
		}
		switch t := tok.(type) {
		case xml.EndElement:
			return nil, true, nil
		case xml.StartElement:
			v, err := xmlValue(d, t, depth)
			return v, false, err
		case xml.CharData:
			if len(bytes.TrimSpace(t)) > 0 {
				return nil, false, fmt.Errorf("text %q outside a value", bytes.TrimSpace(t))
			}
		}
	}
}

func xmlValue(d *xml.Decoder, start xml.StartElement, depth int) (any, error) {
	switch start.Name.Local {
	case "dict":
		m := map[string]any{}
		for {
			k, end, err := nextXMLValue(d, depth+1)
			if err != nil {
				return nil, err
			}
			if end {
				return m, nil
			}
			key, ok := k.(xmlKey)
			if !ok {
				return nil, errors.New("a <dict> value without its <key>")
			}
			v, end, err := nextXMLValue(d, depth+1)
			if err != nil {
				return nil, err
			}
			if end {
				return nil, fmt.Errorf("key %q without a value", string(key))
			}
			if _, ok := v.(xmlKey); ok {
				return nil, fmt.Errorf("key %q followed by another key", string(key))
			}
			m[string(key)] = v
		}
	case "array":
		a := []any{}
		for {
			v, end, err := nextXMLValue(d, depth+1)
			if err != nil {
				return nil, err
			}
			if end {
				return a, nil
			}
			if _, ok := v.(xmlKey); ok {
				return nil, errors.New("a <key> inside an <array>")
			}
			a = append(a, v)
		}
	case "true", "false":
		if err := d.Skip(); err != nil {
			return nil, unexpectedEOF(err)
		}
		return start.Name.Local == "true", nil
	}
	text, err := xmlText(d)
	if err != nil {
		return nil, err
	}
	switch start.Name.Local {
	case "key":
		return xmlKey(text), nil
	case "string":
		return text, nil
	case "integer":
		s := strings.TrimSpace(text)
		if n, err := strconv.ParseInt(s, 0, 64); err == nil {
			return n, nil
		}
		// An unsigned value above the largest int64 keeps its bits, as a binary property list stores it.
		n, err := strconv.ParseUint(s, 0, 64)
		if err != nil {
			return nil, fmt.Errorf("integer %q", s)
		}
		return int64(n), nil
	case "real":
		f, err := strconv.ParseFloat(strings.TrimSpace(text), 64)
		if err != nil {
			return nil, fmt.Errorf("real %q", text)
		}
		return f, nil
	case "date":
		t, err := time.Parse(time.RFC3339, strings.TrimSpace(text))
		if err != nil {
			return nil, fmt.Errorf("date %q", text)
		}
		return t, nil
	case "data":
		b, err := base64.StdEncoding.DecodeString(strings.Map(dropSpace, text))
		if err != nil {
			return nil, errors.New("data that is not base64")
		}
		return b, nil
	}
	return nil, fmt.Errorf("unknown element <%s>", start.Name.Local)
}

// xmlKey is the text of a <key>, kept apart from a <string> so a dictionary can tell its keys from its values.
type xmlKey string

// xmlText is the text of an element that holds text alone, up to its end.
func xmlText(d *xml.Decoder) (string, error) {
	var b strings.Builder
	for {
		tok, err := d.Token()
		if err != nil {
			return "", unexpectedEOF(err)
		}
		switch t := tok.(type) {
		case xml.CharData:
			b.Write(t)
		case xml.EndElement:
			return b.String(), nil
		case xml.StartElement:
			return "", fmt.Errorf("element <%s> inside a text value", t.Name.Local)
		}
	}
}

func dropSpace(r rune) rune {
	if r == ' ' || r == '\t' || r == '\r' || r == '\n' {
		return -1
	}
	return r
}

func unexpectedEOF(err error) error {
	if err == io.EOF {
		return io.ErrUnexpectedEOF
	}
	return err
}

// binaryPlist is a binary property list being decoded: its bytes, the size of its object references, and the offset
// of each object.
type binaryPlist struct {
	data    []byte
	refSize int
	offsets []uint64
}

// decodeBinary decodes a binary property list ("bplist00"): its trailer, its offset table, and then the objects from
// the top one down. Every offset and length is checked against the data, and an object that contains itself fails.
func decodeBinary(data []byte) (any, error) {
	if len(data) < 8+32 {
		return nil, errors.New("binary property list too short")
	}
	trailer := data[len(data)-32:]
	offsetSize := int(trailer[6])
	refSize := int(trailer[7])
	count := binary.BigEndian.Uint64(trailer[8:16])
	top := binary.BigEndian.Uint64(trailer[16:24])
	tableAt := binary.BigEndian.Uint64(trailer[24:32])
	if offsetSize < 1 || offsetSize > 8 || refSize < 1 || refSize > 8 {
		return nil, errors.New("binary property list with a bad trailer")
	}
	body := uint64(len(data) - 32)
	if count == 0 || top >= count || tableAt < 8 || tableAt > body || count > (body-tableAt)/uint64(offsetSize) {
		return nil, errors.New("binary property list with a bad trailer")
	}
	p := &binaryPlist{data: data[:body], refSize: refSize, offsets: make([]uint64, count)}
	for i := range p.offsets {
		at := tableAt + uint64(i*offsetSize)
		off := readUint(data[at : at+uint64(offsetSize)])
		if off < 8 || off >= tableAt {
			return nil, fmt.Errorf("binary property list: object %d at offset %d, outside the objects", i, off)
		}
		p.offsets[i] = off
	}
	return p.object(top, map[uint64]bool{}, 0)
}

func readUint(b []byte) uint64 {
	var n uint64
	for _, c := range b {
		n = n<<8 | uint64(c)
	}
	return n
}

// object decodes the object numbered ref; open holds the containers being decoded, so a cycle fails.
func (p *binaryPlist) object(ref uint64, open map[uint64]bool, depth int) (any, error) {
	if ref >= uint64(len(p.offsets)) {
		return nil, fmt.Errorf("binary property list: reference %d out of range", ref)
	}
	if depth > maxDepth {
		return nil, errors.New("binary property list nested too deep")
	}
	at := p.offsets[ref]
	marker := p.data[at]
	kind, info := marker>>4, int(marker&0x0f)
	at++
	switch kind {
	case 0x0:
		switch info {
		case 0x8:
			return false, nil
		case 0x9:
			return true, nil
		}
		return nil, fmt.Errorf("binary property list: unsupported marker 0x%02x", marker)
	case 0x1:
		size := uint64(1) << info
		b, err := p.bytes(at, size)
		if err != nil {
			return nil, err
		}
		if size == 16 { // a 128-bit integer: its low 64 bits, as an unsigned value is stored
			b = b[8:]
		}
		if size == 8 || size == 16 {
			return int64(binary.BigEndian.Uint64(b)), nil
		}
		if size > 16 {
			return nil, errors.New("binary property list: integer too large")
		}
		return int64(readUint(b)), nil
	case 0x2:
		switch info {
		case 2:
			b, err := p.bytes(at, 4)
			if err != nil {
				return nil, err
			}
			return float64(math.Float32frombits(binary.BigEndian.Uint32(b))), nil
		case 3:
			b, err := p.bytes(at, 8)
			if err != nil {
				return nil, err
			}
			return math.Float64frombits(binary.BigEndian.Uint64(b)), nil
		}
		return nil, fmt.Errorf("binary property list: unsupported marker 0x%02x", marker)
	case 0x3:
		if info != 3 {
			return nil, fmt.Errorf("binary property list: unsupported marker 0x%02x", marker)
		}
		b, err := p.bytes(at, 8)
		if err != nil {
			return nil, err
		}
		secs := math.Float64frombits(binary.BigEndian.Uint64(b))
		if math.IsNaN(secs) || math.IsInf(secs, 0) {
			return nil, errors.New("binary property list: date out of range")
		}
		epoch := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
		return epoch.Add(time.Duration(secs * float64(time.Second))), nil
	case 0x4, 0x5, 0x6, 0xa, 0xd:
		n, at, err := p.length(info, at)
		if err != nil {
			return nil, err
		}
		switch kind {
		case 0x4:
			b, err := p.bytes(at, n)
			if err != nil {
				return nil, err
			}
			return bytes.Clone(b), nil
		case 0x5:
			b, err := p.bytes(at, n)
			if err != nil {
				return nil, err
			}
			return string(b), nil
		case 0x6:
			if n > math.MaxUint64/2 {
				return nil, errors.New("binary property list: string too long")
			}
			b, err := p.bytes(at, 2*n)
			if err != nil {
				return nil, err
			}
			units := make([]uint16, n)
			for i := range units {
				units[i] = binary.BigEndian.Uint16(b[2*i:])
			}
			return string(utf16.Decode(units)), nil
		}
		if open[ref] {
			return nil, errors.New("binary property list: an object contains itself")
		}
		open[ref] = true
		defer delete(open, ref)
		if kind == 0xa {
			refs, err := p.refs(at, n)
			if err != nil {
				return nil, err
			}
			a := make([]any, 0, len(refs))
			for _, r := range refs {
				v, err := p.object(r, open, depth+1)
				if err != nil {
					return nil, err
				}
				a = append(a, v)
			}
			return a, nil
		}
		if n > math.MaxUint64/2 {
			return nil, errors.New("binary property list: dictionary too large")
		}
		refs, err := p.refs(at, 2*n)
		if err != nil {
			return nil, err
		}
		m := make(map[string]any, n)
		for i := uint64(0); i < n; i++ {
			k, err := p.object(refs[i], open, depth+1)
			if err != nil {
				return nil, err
			}
			key, ok := k.(string)
			if !ok {
				return nil, errors.New("binary property list: a dictionary key that is not a string")
			}
			v, err := p.object(refs[n+i], open, depth+1)
			if err != nil {
				return nil, err
			}
			m[key] = v
		}
		return m, nil
	}
	return nil, fmt.Errorf("binary property list: unsupported marker 0x%02x", marker)
}

// length is the count of an object whose marker's low nibble is info: the nibble itself, or the integer that follows
// when the nibble is 0xF. at moves past the integer.
func (p *binaryPlist) length(info int, at uint64) (uint64, uint64, error) {
	if info != 0x0f {
		return uint64(info), at, nil
	}
	b, err := p.bytes(at, 1)
	if err != nil {
		return 0, 0, err
	}
	if b[0]>>4 != 0x1 || b[0]&0x0f > 3 {
		return 0, 0, errors.New("binary property list: bad length")
	}
	size := uint64(1) << (b[0] & 0x0f)
	n, err := p.bytes(at+1, size)
	if err != nil {
		return 0, 0, err
	}
	return readUint(n), at + 1 + size, nil
}

// bytes is the n bytes at offset at, or an error when they run past the objects.
func (p *binaryPlist) bytes(at, n uint64) ([]byte, error) {
	if at > uint64(len(p.data)) || n > uint64(len(p.data))-at {
		return nil, errors.New("binary property list: object runs past the end")
	}
	return p.data[at : at+n], nil
}

// refs reads n object references at offset at.
func (p *binaryPlist) refs(at, n uint64) ([]uint64, error) {
	if n > uint64(len(p.data))/uint64(p.refSize) {
		return nil, errors.New("binary property list: object runs past the end")
	}
	b, err := p.bytes(at, n*uint64(p.refSize))
	if err != nil {
		return nil, err
	}
	out := make([]uint64, n)
	for i := range out {
		out[i] = readUint(b[i*p.refSize : (i+1)*p.refSize])
	}
	return out, nil
}
