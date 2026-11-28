package launchdjobs

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// The binary fixture was written by macOS's plutil from an XML definition holding every type a property list has: a
// dictionary, an array, ASCII and UTF-16 strings, small and 64-bit integers, a real, a Boolean, a date, and data.
func TestDecodeBinary(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "library", "com.example.daily.plist"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(data, []byte("bplist00")) {
		t.Fatal("the fixture is not a binary property list")
	}
	got, err := decodePlist(data)
	if err != nil {
		t.Fatalf("decodePlist(binary fixture) = %v", err)
	}
	want := map[string]any{
		"Label":                 "com.example.daily",
		"ProgramArguments":      []any{"/opt/example/bin/daily", "--note=café ☕"},
		"StartCalendarInterval": map[string]any{"Hour": int64(2), "Minute": int64(30), "Day": int64(1)},
		"Disabled":              true,
		"Nice":                  1.5,
		"Big":                   int64(5000000000),
		"Stamp":                 time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		"Blob":                  []byte("hello"),
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("decodePlist(binary fixture) =\n%#v\nwant\n%#v", got, want)
	}
}

// A binary property list cut anywhere fails to decode, and never panics or reads past its end.
func TestDecodeBinaryTruncated(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "library", "com.example.daily.plist"))
	if err != nil {
		t.Fatal(err)
	}
	for n := 8; n < len(data); n++ {
		if _, err := decodePlist(data[:n]); err == nil {
			t.Errorf("decodePlist(the fixture's first %d of %d bytes) = nil error", n, len(data))
		}
	}
}

// A binary property list whose array holds itself fails, rather than recurse until the stack is spent.
func TestDecodeBinaryCycle(t *testing.T) {
	// Object 0, at offset 8, is an array of one element: object 0.
	data := []byte("bplist00")
	data = append(data, 0xa1, 0x00)
	table := len(data)
	data = append(data, 0x08)
	trailer := make([]byte, 32)
	trailer[6], trailer[7] = 1, 1 // one-byte offsets and references
	trailer[15] = 1               // one object
	trailer[31] = byte(table)     // the offset table
	data = append(data, trailer...)
	if _, err := decodePlist(data); err == nil {
		t.Error("decodePlist(an array that holds itself) = nil error")
	}
}

func TestDecodeXML(t *testing.T) {
	got, err := decodePlist([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>S</key><string>a &lt;b&gt; &amp; c</string>
	<key>Empty</key><string/>
	<key>I</key><integer>-42</integer>
	<key>U</key><integer>18446744073709551615</integer>
	<key>R</key><real>2.5</real>
	<key>T</key><true/>
	<key>F</key><false/>
	<key>D</key><date>2026-01-02T03:04:05Z</date>
	<key>B</key><data>
		aGVs
		bG8=
	</data>
	<key>A</key><array><integer>1</integer><dict/></array>
</dict>
</plist>`))
	if err != nil {
		t.Fatalf("decodePlist(XML) = %v", err)
	}
	want := map[string]any{
		"S": "a <b> & c", "Empty": "", "I": int64(-42), "U": int64(-1), "R": 2.5, "T": true, "F": false,
		"D": time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), "B": []byte("hello"),
		"A": []any{int64(1), map[string]any{}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("decodePlist(XML) =\n%#v\nwant\n%#v", got, want)
	}
}

// What is not a property list in XML or binary format fails with an error.
func TestDecodePlistRejects(t *testing.T) {
	for name, text := range map[string]string{
		"text format":        `{ Label = "x"; }`,
		"empty":              ``,
		"other root":         `<dict></dict>`,
		"empty plist":        `<plist></plist>`,
		"unclosed":           `<plist><dict><key>a</key><string>b</string>`,
		"key without value":  `<plist><dict><key>a</key></dict></plist>`,
		"value without key":  `<plist><dict><string>b</string></dict></plist>`,
		"two keys":           `<plist><dict><key>a</key><key>b</key></dict></plist>`,
		"key in array":       `<plist><array><key>a</key></array></plist>`,
		"bad integer":        `<plist><integer>x</integer></plist>`,
		"bad real":           `<plist><real>x</real></plist>`,
		"bad date":           `<plist><date>yesterday</date></plist>`,
		"bad data":           `<plist><data>!!!</data></plist>`,
		"unknown element":    `<plist><set/></plist>`,
		"element in text":    `<plist><string>a<b/></string></plist>`,
		"text outside value": `<plist>loose<dict/></plist>`,
		"binary too short":   `bplist00`,
	} {
		if _, err := decodePlist([]byte(text)); err == nil {
			t.Errorf("decodePlist(%s) = nil error", name)
		}
	}
}

// A nesting deeper than any job definition fails, in either format.
func TestDecodePlistTooDeep(t *testing.T) {
	var b bytes.Buffer
	b.WriteString("<plist>")
	for range maxDepth + 2 {
		b.WriteString("<array>")
	}
	if _, err := decodePlist(b.Bytes()); err == nil {
		t.Error("decodePlist(arrays nested too deep) = nil error")
	}
}
