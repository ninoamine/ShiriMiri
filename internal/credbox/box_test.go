package credbox

import (
	"bytes"
	"testing"
)

func TestSealOpen(t *testing.T) {
	b, err := New("a-long-enough-passphrase")
	if err != nil {
		t.Fatal(err)
	}
	s, err := b.Seal([]byte("hunter2"), "ctx/name")
	if err != nil || bytes.Contains(s, []byte("hunter2")) {
		t.Fatalf("seal: %v %q", err, s)
	}
	if got, err := b.Open(s, "ctx/name"); err != nil || string(got) != "hunter2" {
		t.Fatalf("open: %v %q", err, got)
	}
	if _, err := b.Open(s, "other/name"); err == nil {
		t.Fatal("a value must not open under another owner")
	}
	b2, _ := New("another-long-passphrase")
	if _, err := b2.Open(s, "ctx/name"); err == nil {
		t.Fatal("wrong key must fail")
	}
}

func TestNoKey(t *testing.T) {
	b, err := New("")
	if err != nil || b != nil {
		t.Fatalf("empty key should give a nil box: %v %v", b, err)
	}
	if _, err := b.Seal([]byte("x"), ""); err != ErrNoKey {
		t.Fatalf("got %v", err)
	}
	if _, err := New("short"); err == nil {
		t.Fatal("short keys must be refused")
	}
}
