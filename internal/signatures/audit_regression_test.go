package signatures

import (
	"encoding/base64"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolvePathDoesNotDoubleJSONFilename(t *testing.T) {
	dir := t.TempDir()
	c1 := NewCache("")
	p1 := c1.ResolvePath(dir)
	want := filepath.Join(dir, "tool_signature_cache.json")
	if p1 != want {
		t.Fatalf("ResolvePath(dir) = %q, want %q", p1, want)
	}

	c2 := NewCache("")
	p2 := c2.ResolvePath(want)
	if p2 != want {
		t.Fatalf("ResolvePath(jsonPath) = %q, want %q (must not double filename)", p2, want)
	}
	if strings.Count(p2, "tool_signature_cache.json") != 1 {
		t.Fatalf("ResolvePath doubled filename: %q", p2)
	}
}

func TestValidThoughtSignatureRejectsControlCharsAndEmptyDecode(t *testing.T) {
	validSig := base64.StdEncoding.EncodeToString([]byte("real-signature-bytes"))
	if !ValidThoughtSignature(validSig) {
		t.Fatalf("expected valid base64 signature to pass")
	}
	rejected := []string{
		"",
		"   ",
		validSig + "\r\n",
		validSig[:4] + "\n" + validSig[4:],
		"====",
		"not*base64!",
	}
	for _, s := range rejected {
		if ValidThoughtSignature(s) {
			t.Errorf("ValidThoughtSignature(%q) = true, want false", s)
		}
	}
}

func TestMarkTurnConflictWithholdsTurnLookup(t *testing.T) {
	c := NewCache(filepath.Join(t.TempDir(), "sig.json"))
	sig := base64.StdEncoding.EncodeToString([]byte("sig-alpha"))
	proof := &TurnSignatureProof{
		State:      "exact",
		Owners:     []string{"fc:0:get_weather"},
		Signatures: []string{sig},
	}
	if !c.RememberTurn("scope-1", "turn-1", proof) {
		t.Fatalf("RememberTurn returned false, want true")
	}
	if ok, got := c.LookupTurn("scope-1", "turn-1"); !ok || got == nil || len(got.Signatures) != 1 {
		t.Fatalf("expected initial hit, got ok=%v proof=%#v", ok, got)
	}
	c.MarkTurnConflict("scope-1", "turn-1")
	if ok, got := c.LookupTurn("scope-1", "turn-1"); !ok || got != nil {
		t.Fatalf("expected conflict (ok=true, proof=nil) after MarkTurnConflict, got ok=%v proof=%#v", ok, got)
	}
}
