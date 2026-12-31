// Package rollback is the single home of the rollback-method policy of
// change jobs (update, compose apply): the method constants, their
// canonical fallback order, the default list, list parsing and
// validation, the configuration-level selection with its drop reasons,
// and the chain derivation for specs written before the method list
// existed. store, jobs, dispatch, web and the worker all import it, so a
// new method or a policy change is a one-package change.
//
// The JSON and database boundaries keep plain strings (Spec.Methods,
// the stacks.rollback_methods CSV column); FromStrings/ToStrings convert
// at those boundaries, everything inside works on the typed Method so a
// typo cannot silently degrade into another method.
package rollback

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
)

// Method is one rollback method of a change job's method chain.
type Method string

const (
	// MethodRestic is a snapshot of the configured repository.
	MethodRestic Method = "restic"
	// MethodReflink is a copy-on-write FICLONE copy inside the stack
	// directory (btrfs, XFS, OCFS2 only).
	MethodReflink Method = "reflink"
	// MethodTar is an ephemeral tar.zst copy inside the stack directory.
	MethodTar Method = "tar"
	// MethodNone is continue without a rollback point (DANGEROUS, gated
	// by STACKBELAY_ALLOW_NO_BACKUP).
	MethodNone Method = "none"
)

// order is the canonical fallback ladder, best to last resort. The
// stored list holds only the checked set; the order is fixed policy, not
// user data.
var order = []Method{MethodRestic, MethodReflink, MethodTar, MethodNone}

// All returns every known method in canonical order (the rows of the
// settings-UI list editor).
func All() []Method { return slices.Clone(order) }

// Known reports whether m is a known rollback method.
func Known(m Method) bool { return slices.Contains(order, m) }

// Canonical returns the given methods in canonical order: known methods
// in order, unknown ones appended in sorted order (Select drops them
// with a reason).
func Canonical(methods []Method) []Method {
	remaining := make(map[Method]bool, len(methods))
	for _, m := range methods {
		remaining[m] = true
	}
	var out []Method
	for _, m := range order {
		if remaining[m] {
			out = append(out, m)
			delete(remaining, m)
		}
	}
	var unknown []Method
	for m := range remaining {
		unknown = append(unknown, m)
	}
	sort.Slice(unknown, func(i, j int) bool { return unknown[i] < unknown[j] })
	return append(out, unknown...)
}

// DefaultCSV is the rollback-method list of a new stack: restic, reflink
// and tar. tar works without any setup, so every stack has a rollback
// point from the start; reflink and restic are pre-armed and activate
// once their precondition holds. Keep in sync with the DEFAULT of
// migration 0025 and the ForgetStack reset.
const DefaultCSV = "restic,reflink,tar"

// Default returns the default method list of a new stack.
func Default() []Method { return []Method{MethodRestic, MethodReflink, MethodTar} }

// Parse splits a stored comma-separated method list.
func Parse(csv string) []Method {
	if csv == "" {
		return nil
	}
	parts := strings.Split(csv, ",")
	out := make([]Method, len(parts))
	for i, p := range parts {
		out[i] = Method(p)
	}
	return out
}

// Format joins a method list into its stored comma-separated form.
func Format(methods []Method) string {
	parts := make([]string, len(methods))
	for i, m := range methods {
		parts[i] = string(m)
	}
	return strings.Join(parts, ",")
}

// FromStrings converts a string list at a JSON/form boundary to methods.
func FromStrings(list []string) []Method {
	out := make([]Method, len(list))
	for i, s := range list {
		out[i] = Method(s)
	}
	return out
}

// ToStrings converts methods to a string list at a JSON/template boundary.
func ToStrings(list []Method) []string {
	out := make([]string, len(list))
	for i, m := range list {
		out[i] = string(m)
	}
	return out
}

// Valid checks a method list: at least one known method, no duplicates.
// The stored order is canonical (Canonical); the order given here does
// not matter.
func Valid(methods []Method) error {
	if len(methods) == 0 {
		return errors.New("at least one rollback method is required")
	}
	seen := make(map[Method]bool, len(methods))
	for _, m := range methods {
		if !Known(m) {
			return fmt.Errorf("unknown rollback method %q", m)
		}
		if seen[m] {
			return fmt.Errorf("duplicate rollback method %q", m)
		}
		seen[m] = true
	}
	return nil
}

// Drop is a method-list entry that is not available by configuration,
// with the reason. It travels to the worker in the job spec so the worker
// can skip the entry with the reason in the job log.
type Drop struct {
	Method Method `json:"method"`
	Reason string `json:"reason"`
}

// Selection is the configuration-level evaluation of a stack's method
// list: what the dispatcher puts into the job spec and what the web gates
// derive from. The worker re-checks availability at job start (repository
// reachability, the reflink probe).
type Selection struct {
	// Chain is the ordered list of entries available by configuration.
	Chain []Method
	// WonWithoutSnapshot reports whether continue-without wins the chain
	// even when every runtime check succeeds (no restic, reflink or tar
	// entry before it): the web shows a standing warning for such stacks
	// and confirms when an update schedule is saved.
	WonWithoutSnapshot bool
	// Dropped lists the entries not available by configuration.
	Dropped []Drop
}

// NeedsRepo reports whether the chain needs repository settings: every
// entry is restic (reflink, tar and continue-without run without one).
func (sel Selection) NeedsRepo() bool { return ChainNeedsRepo(sel.Chain) }

// ChainNeedsRepo reports whether every entry of the chain is restic. An
// empty chain needs no repository.
func ChainNeedsRepo(chain []Method) bool {
	if len(chain) == 0 {
		return false
	}
	for _, m := range chain {
		if m != MethodRestic {
			return false
		}
	}
	return true
}

// Select evaluates a stack's method list at configuration level, walked
// in canonical order. hasRepo reports whether the stack has a repository
// configured; allowNoBackup is the STACKBELAY_ALLOW_NO_BACKUP gate;
// reflinkOK reports whether the stack's filesystem supports reflink
// copies (injected in tests). "No repository configured" and "repository
// unreachable" are the same case for restic — the latter is only
// detectable in the worker at job start; reflink availability is
// re-checked authoritatively there too. Entries unavailable by
// configuration land in Dropped: the worker skips them (info-logged with
// their reason, not tried and not counted as positions) and names them
// when no entry wins.
func Select(methods []Method, hasRepo, allowNoBackup, reflinkOK bool) Selection {
	var sel Selection
	for _, m := range Canonical(methods) {
		switch m {
		case MethodRestic:
			if hasRepo {
				sel.Chain = append(sel.Chain, m)
			} else {
				sel.Dropped = append(sel.Dropped, Drop{Method: m, Reason: "the stack has no repository configured"})
			}
		case MethodReflink:
			if reflinkOK {
				sel.Chain = append(sel.Chain, m)
			} else {
				sel.Dropped = append(sel.Dropped, Drop{Method: m, Reason: "the filesystem does not support reflink copies (needs btrfs, XFS or OCFS2)"})
			}
		case MethodTar:
			sel.Chain = append(sel.Chain, m)
		case MethodNone:
			if !allowNoBackup {
				sel.Dropped = append(sel.Dropped, Drop{Method: m, Reason: "STACKBELAY_ALLOW_NO_BACKUP is not set"})
				continue
			}
			if !slices.Contains(sel.Chain, MethodTar) &&
				!slices.Contains(sel.Chain, MethodReflink) &&
				!slices.Contains(sel.Chain, MethodRestic) {
				sel.WonWithoutSnapshot = true
			}
			sel.Chain = append(sel.Chain, m)
		default:
			sel.Dropped = append(sel.Dropped, Drop{Method: m, Reason: "unknown rollback method"})
		}
	}
	return sel
}

// Derive returns the method chain of a change job: the given list, or —
// for specs written before the method list existed — a single-entry
// chain derived from the backup flag (true: restic, false: continue-
// without). This replaces the per-option methods() copies.
func Derive(methods []Method, backup bool) []Method {
	if len(methods) > 0 {
		return methods
	}
	if backup {
		return []Method{MethodRestic}
	}
	return []Method{MethodNone}
}
