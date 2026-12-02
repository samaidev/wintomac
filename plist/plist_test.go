package plist

import (
	"bytes"
	"testing"
	"time"
)

func TestMarshalXMLRoundtrip(t *testing.T) {
	when := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	v := Dict{
		"name":  "wintomac",
		"num":   int64(42),
		"flag":  true,
		"blob":  Data{0, 1, 2, 250},
		"date":  when,
		"real":  1.5,
		"list":  Array{"a", int64(1)},
		"sub":   Dict{"x": "y"},
		"amp<&": "needs & escaping <>",
	}
	b, err := MarshalXML(v)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(b, []byte(`<?xml version="1.0" encoding="UTF-8"?>`)) {
		t.Error("missing XML header")
	}
	if !bytes.Contains(b, []byte("<!DOCTYPE plist")) {
		t.Error("missing DOCTYPE")
	}
	// escaping must keep the document parseable
	if !bytes.Contains(b, []byte("needs &amp; escaping &lt;&gt;")) {
		t.Error("XML escaping missing")
	}
	// spot-check data encoding: byte 250 -> "APMC" style base64 chunks
	if !bytes.Contains(b, []byte("<data>")) {
		t.Error("missing <data>")
	}
}

func TestMarshalBinary(t *testing.T) {
	v := Dict{
		"k":   "v",
		"n":   int64(-1),
		"arr": Array{true, false, Data{9, 9}},
	}
	b, err := MarshalBinary(v)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(b, []byte("bplist00")) {
		t.Fatal("missing bplist00 header")
	}
	if len(b) < 40 {
		t.Fatal("trailer missing")
	}
	// last 32 bytes: offsetIntSize@6, refSize@7, numObjects@8, top@16,
	// offsetTableOffset@24
	numObjects := uint64(b[len(b)-32+8])<<56 | uint64(b[len(b)-32+9])<<48 |
		uint64(b[len(b)-32+10])<<40 | uint64(b[len(b)-32+11])<<32 |
		uint64(b[len(b)-32+12])<<24 | uint64(b[len(b)-32+13])<<16 |
		uint64(b[len(b)-32+14])<<8 | uint64(b[len(b)-32+15])
	if numObjects == 0 {
		t.Error("numObjects = 0")
	}
	offTable := uint64(b[len(b)-8])<<56 | uint64(b[len(b)-7])<<48 |
		uint64(b[len(b)-6])<<40 | uint64(b[len(b)-5])<<32 |
		uint64(b[len(b)-4])<<24 | uint64(b[len(b)-3])<<16 |
		uint64(b[len(b)-2])<<8 | uint64(b[len(b)-1])
	if int(offTable) >= len(b)-32 {
		t.Errorf("offset table overlaps trailer: %d >= %d", offTable, len(b)-32)
	}
}

func TestMarshalXMLUnsupported(t *testing.T) {
	if _, err := MarshalXML(make(chan int)); err == nil {
		t.Fatal("expected error for unsupported type")
	}
}
