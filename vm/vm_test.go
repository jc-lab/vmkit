package vm

import (
	"fmt"
	"testing"
)

func TestTextKeys(t *testing.T) {
	got, err := TextKeys("aB-_\\|~?\n")
	want := `[[a] [shift b] [-] [shift -] [\] [shift \] [shift ` + "`" + `] [shift /] [enter]]`
	if err != nil || fmt.Sprint(got) != want {
		t.Errorf("%v, %v", got, err)
	}
	for _, k := range got {
		if _, err := LookupKeys(k); err != nil {
			t.Error(err)
		}
	}
	if _, err := TextKeys("한"); err == nil {
		t.Error("a letter without a key was accepted")
	}
	if len(shifted) != len(unshifted) {
		t.Error("the tables of shifted keys differ")
	}
}

func TestSpec(t *testing.T) {
	for _, n := range []string{"", "..", ".x", "a/b", `a\b`, "a:b", "x "} {
		if (&Spec{Name: n}).Normalize() == nil {
			t.Errorf("name %q was accepted", n)
		}
	}
	for _, d := range []DriveSpec{{}, {Kind: Disk}, {Kind: CDROM, Size: 1}} {
		if d.Check() == nil {
			t.Errorf("drive %+v was accepted", d)
		}
	}
}

func TestFindSnapshot(t *testing.T) {
	l := []Snapshot{{ID: "1", Name: "a"}, {ID: "2", Name: "b"}, {ID: "3", Name: "b"}}
	if s, err := FindSnapshot(l, "A"); err != nil || s.ID != "1" {
		t.Error(s, err)
	}
	if s, err := FindSnapshot(l, "3"); err != nil || s.ID != "3" {
		t.Error(s, err)
	}
	if _, err := FindSnapshot(l, "b"); err == nil {
		t.Error("an ambiguous name was accepted")
	}
}
