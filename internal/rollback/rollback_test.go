package rollback

import (
	"reflect"
	"testing"
)

// TestSelect is the characterization of the configuration-level method
// evaluation, ported from the store tests when the policy moved here.
func TestSelect(t *testing.T) {
	for _, tc := range []struct {
		name          string
		list          string
		hasRepo       bool
		allowNoBackup bool
		reflinkOK     bool
		wantChain     []Method
		wantWon       bool
		wantNeedsRepo bool
		wantDrops     int
	}{
		{"restic only, repo", "restic", true, false, false, []Method{MethodRestic}, false, true, 0},
		{"restic only, no repo", "restic", false, false, false, nil, false, false, 1},
		{"default list, repo, reflink ok", "restic,reflink,tar", true, false, true, []Method{MethodRestic, MethodReflink, MethodTar}, false, false, 0},
		{"default list, repo, no reflink", "restic,reflink,tar", true, false, false, []Method{MethodRestic, MethodTar}, false, false, 1},
		{"default list, no repo, reflink ok", "restic,reflink,tar", false, false, true, []Method{MethodReflink, MethodTar}, false, false, 1},
		{"default list, no repo, no reflink", "restic,reflink,tar", false, false, false, []Method{MethodTar}, false, false, 2},
		{"restic+none, repo, gate open", "restic,none", true, true, false, []Method{MethodRestic, MethodNone}, false, false, 0},
		{"restic+none, repo, gate closed", "restic,none", true, false, false, []Method{MethodRestic}, false, true, 1},
		{"restic+none, no repo, gate open", "restic,none", false, true, false, []Method{MethodNone}, true, false, 1},
		{"restic+none, no repo, gate closed", "restic,none", false, false, false, nil, false, false, 2},
		{"reflink+none, reflink ok, gate open", "reflink,none", false, true, true, []Method{MethodReflink, MethodNone}, false, false, 0},
		{"reflink+none, no reflink, gate open", "reflink,none", false, true, false, []Method{MethodNone}, true, false, 1},
		{"tar only, no repo", "tar", false, false, false, []Method{MethodTar}, false, false, 0},
		{"tar before none", "tar,none", false, true, false, []Method{MethodTar, MethodNone}, false, false, 0},
		{"stored non-canonically: none,tar", "none,tar", false, true, false, []Method{MethodTar, MethodNone}, false, false, 0},
		{"stored non-canonically: tar,restic", "tar,restic", true, false, false, []Method{MethodRestic, MethodTar}, false, false, 0},
		{"reflink before restic stored non-canonically", "tar,reflink,restic", true, false, true, []Method{MethodRestic, MethodReflink, MethodTar}, false, false, 0},
		{"none only, gate open", "none", false, true, false, []Method{MethodNone}, true, false, 0},
		{"none only, gate closed", "none", true, false, false, nil, false, false, 1},
		{"unknown method dropped with reason", "tar,bogus", false, false, false, []Method{MethodTar}, false, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sel := Select(Parse(tc.list), tc.hasRepo, tc.allowNoBackup, tc.reflinkOK)
			if !reflect.DeepEqual(sel.Chain, tc.wantChain) {
				t.Errorf("chain = %v, want %v", sel.Chain, tc.wantChain)
			}
			if sel.WonWithoutSnapshot != tc.wantWon {
				t.Errorf("WonWithoutSnapshot = %t, want %t", sel.WonWithoutSnapshot, tc.wantWon)
			}
			if sel.NeedsRepo() != tc.wantNeedsRepo {
				t.Errorf("NeedsRepo = %t, want %t", sel.NeedsRepo(), tc.wantNeedsRepo)
			}
			if len(sel.Dropped) != tc.wantDrops {
				t.Errorf("dropped = %v, want %d entries", sel.Dropped, tc.wantDrops)
			}
		})
	}
}

// TestDerive is the characterization of the chain derivation, ported from
// the jobs UpdateOptions.methods tests when the policy moved here.
func TestDerive(t *testing.T) {
	for _, tc := range []struct {
		methods []Method
		backup  bool
		want    []Method
	}{
		{nil, false, []Method{MethodNone}},
		{nil, true, []Method{MethodRestic}},
		{[]Method{MethodTar}, false, []Method{MethodTar}},
		{[]Method{MethodTar}, true, []Method{MethodTar}},
		{[]Method{MethodRestic, MethodNone}, true, []Method{MethodRestic, MethodNone}},
		{[]Method{MethodNone}, false, []Method{MethodNone}},
	} {
		if got := Derive(tc.methods, tc.backup); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("Derive(%v, %t) = %v, want %v", tc.methods, tc.backup, got, tc.want)
		}
	}
}

func TestCanonical(t *testing.T) {
	// Known methods in canonical order, unknown appended sorted.
	got := Canonical([]Method{MethodNone, "bogus", MethodTar, MethodRestic, "aaa"})
	want := []Method{MethodRestic, MethodTar, MethodNone, "aaa", "bogus"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Canonical = %v, want %v", got, want)
	}
	if got := All(); !reflect.DeepEqual(got, []Method{MethodRestic, MethodReflink, MethodTar, MethodNone}) {
		t.Errorf("All = %v", got)
	}
}

func TestValid(t *testing.T) {
	for _, methods := range [][]Method{nil, {}, {"bogus"}, {MethodTar, MethodTar}} {
		if err := Valid(methods); err == nil {
			t.Errorf("Valid(%v) succeeded", methods)
		}
	}
	if err := Valid([]Method{MethodRestic, MethodTar, MethodNone}); err != nil {
		t.Errorf("Valid: %v", err)
	}
}

func TestParseFormat(t *testing.T) {
	if got := Parse(Format([]Method{MethodRestic, MethodTar})); !reflect.DeepEqual(got, []Method{MethodRestic, MethodTar}) {
		t.Errorf("parse/format round trip: %v", got)
	}
	if got := Parse(""); got != nil {
		t.Errorf("Parse(\"\") = %v", got)
	}
	if got := ToStrings(FromStrings([]string{"restic", "tar"})); !reflect.DeepEqual(got, []string{"restic", "tar"}) {
		t.Errorf("string round trip: %v", got)
	}
	if DefaultCSV != "restic,reflink,tar" || !reflect.DeepEqual(Default(), []Method{MethodRestic, MethodReflink, MethodTar}) {
		t.Errorf("default: %q %v", DefaultCSV, Default())
	}
}
