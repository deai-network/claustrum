package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"testing"
)

var testSealContext = sealContext{Kind: "pack", Cache: testCache, Agent: testAgent, Name: "p-" + testCache}

func mustSeal(t *testing.T, plain []byte) []byte {
	t.Helper()
	sealed, err := seal(testKey, testSealContext, plain)
	if err != nil {
		t.Fatal(err)
	}
	return sealed
}

func TestSealOpens(t *testing.T) {
	for _, plain := range [][]byte{{}, []byte("x"), bytes.Repeat([]byte("abcdefgh"), 100_000)} {
		sealed := mustSeal(t, plain)
		if len(sealed) != 8+32+len(plain)+16 || string(sealed[:8]) != "\x9fOC\x01\r\n\x1a\x00" {
			t.Fatalf("%d bytes for %d", len(sealed), len(plain))
		}
		got, err := open(testKey, testSealContext, sealed)
		if err != nil || !bytes.Equal(got, plain) {
			t.Fatal(err)
		}
	}
	if _, err := seal(testKey[:16], testSealContext, nil); err == nil {
		t.Error("a short key seals")
	}
}

func TestEveryFlippedByteIsDamaged(t *testing.T) {
	sealed := mustSeal(t, []byte("some contents"))
	for i := range sealed {
		b := bytes.Clone(sealed)
		b[i] ^= 1
		if _, err := open(testKey, testSealContext, b); !errors.Is(err, errDamaged) {
			t.Fatalf("byte %d: %v", i, err)
		}
	}
	for n := range sealed {
		if _, err := open(testKey, testSealContext, sealed[:n]); !errors.Is(err, errDamaged) {
			t.Fatalf("cut to %d: %v", n, err)
		}
	}
	if _, err := open(testKey, testSealContext, append(sealed, 0)); !errors.Is(err, errDamaged) {
		t.Fatal("one byte more:", err)
	}
}

func TestOtherNameAgentCacheOrKeyDoesNotOpen(t *testing.T) {
	sealed := mustSeal(t, []byte("some contents"))
	for name, change := range map[string]func(*sealContext){
		"kind":  func(c *sealContext) { c.Kind = "index" },
		"cache": func(c *sealContext) { c.Cache = testAgent },
		"agent": func(c *sealContext) { c.Agent = testCache },
		"name":  func(c *sealContext) { c.Name = "index" },
	} {
		c := testSealContext
		change(&c)
		if _, err := open(testKey, c, sealed); !errors.Is(err, errDamaged) {
			t.Errorf("other %s: %v", name, err)
		}
	}
	key := bytes.Clone(testKey)
	key[31] ^= 1
	if _, err := open(key, testSealContext, sealed); !errors.Is(err, errDamaged) {
		t.Error("other key:", err)
	}
}

func TestTwoSealsOfTheSameShareNoBlock(t *testing.T) {
	plain := bytes.Repeat([]byte{0}, 4096)
	a, b := mustSeal(t, plain), mustSeal(t, plain)
	seen := map[string]bool{}
	for _, sealed := range [][]byte{a, b} {
		for i := 8; i+16 <= len(sealed); i += 16 {
			if seen[string(sealed[i:i+16])] {
				t.Fatal("a block twice")
			}
			seen[string(sealed[i:i+16])] = true
		}
	}
}

func TestSealAgainstFixedVector(t *testing.T) {
	data, err := os.ReadFile("testdata/seal_vector.json")
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Key, Plain, Sealed       []byte
		Kind, Cache, Agent, Name string
	}
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatal(err)
	}
	ctx := sealContext{v.Kind, v.Cache, v.Agent, v.Name}
	got, err := open(v.Key, ctx, v.Sealed)
	if err != nil || len(v.Plain) == 0 || !bytes.Equal(got, v.Plain) {
		t.Fatal(err)
	}
}

func TestTooMuchForOneStoredFile(t *testing.T) {
	if maxSealed != 1<<30 {
		t.Fatal("the limit is", maxSealed)
	}
	old := maxSealed
	t.Cleanup(func() { maxSealed = old })
	maxSealed = 100
	fits := mustSeal(t, make([]byte, 100-sealLen))
	if len(fits) != 100 {
		t.Fatal(len(fits))
	}
	if _, err := seal(testKey, testSealContext, make([]byte, 101-sealLen)); codeOf(err) != "io" {
		t.Error("one byte too much is sealed:", err)
	}
	if _, err := open(testKey, testSealContext, fits); err != nil {
		t.Error(err)
	}
	maxSealed = 99
	if _, err := open(testKey, testSealContext, fits); !errors.Is(err, errDamaged) {
		t.Error("a stored file over the limit opens:", err)
	}
}
