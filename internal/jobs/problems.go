package jobs

import (
	"slices"
	"strings"

	"github.com/bit-engineering/stackbelay/internal/docker"
)

// Issue #70: rollback by state delta. A change job (update, compose
// apply) captures the stack's problem set at job start and again after
// the change settled; it rolls back iff a problem appears that was not
// there before. A stack that was degraded before and is degraded the
// same way after is accepted (with a note in the job log) — updating or
// editing a degraded stack must stay possible, and reverting a
// pre-existing problem (e.g. an expired certificate on a host mount)
// would be pointless. The invariant: after any change job the stack is
// never worse than before it — improved, unchanged, or restored.

// problemKind is the kind of a service's problem. The comparison is per
// (service, kind) pair, so "db unhealthy" turning into "db not running"
// counts as a new problem (worse), not as the same one.
type problemKind string

const (
	kindNotRunning problemKind = "not running" // no container, or created/paused/...
	kindExited     problemKind = "exited"      // exited or dead
	kindRestarting problemKind = "restarting"
	kindUnhealthy  problemKind = "unhealthy" // running, healthcheck failing
)

// problem is one (service, kind) pair of the stack's problem set.
type problem struct {
	service string
	kind    problemKind
}

func (p problem) String() string { return p.service + " (" + string(p.kind) + ")" }

// problemSet captures the problems of the stack's services. "starting"
// (the healthcheck start period) is a wait, not a problem; a running
// service without a healthcheck or healthy is fine. Orphan containers
// (services no longer in the compose file) are not part of the set.
func problemSet(services []docker.ServiceState) map[problem]bool {
	set := map[problem]bool{}
	for _, s := range services {
		if !s.Defined {
			continue
		}
		switch {
		case s.State == "":
			set[problem{s.Name, kindNotRunning}] = true // no container
		case s.State == "exited" || s.State == "dead":
			set[problem{s.Name, kindExited}] = true
		case s.State == "restarting":
			set[problem{s.Name, kindRestarting}] = true
		case s.State != "running":
			set[problem{s.Name, kindNotRunning}] = true // created, paused, ...
		case s.Health == "unhealthy":
			set[problem{s.Name, kindUnhealthy}] = true
		}
	}
	return set
}

// afterProblemSet captures the problem set after the change settled. On
// a settle timeout (timedOut), the services the health wait was still
// waiting for count as unhealthy: a service that was fine before and
// does not become healthy within the wait window is a new problem.
// Their natural kind is kept where problemSet already records one
// (exited, restarting, not running); only "starting" — which problemSet
// treats as a wait — is upgraded to unhealthy.
func afterProblemSet(services []docker.ServiceState, verify []string, timedOut bool) map[problem]bool {
	set := problemSet(services)
	if !timedOut {
		return set
	}
	byName := make(map[string]docker.ServiceState, len(services))
	for _, s := range services {
		byName[s.Name] = s
	}
	for _, name := range verify {
		s, ok := byName[name]
		if !ok {
			set[problem{name, kindNotRunning}] = true
			continue
		}
		if s.State == "running" && s.Health == "starting" {
			set[problem{name, kindUnhealthy}] = true
		}
	}
	return set
}

// newProblems returns the problems in after that were not in before,
// sorted for stable messages.
func newProblems(before, after map[problem]bool) []problem {
	var out []problem
	for p := range after {
		if !before[p] {
			out = append(out, p)
		}
	}
	slices.SortFunc(out, func(a, b problem) int {
		if c := strings.Compare(a.service, b.service); c != 0 {
			return c
		}
		return strings.Compare(string(a.kind), string(b.kind))
	})
	return out
}

// formatProblems renders a problem list for log lines and errors:
// "db (unhealthy), web (exited)".
func formatProblems(ps []problem) string {
	parts := make([]string, len(ps))
	for i, p := range ps {
		parts[i] = p.String()
	}
	return strings.Join(parts, ", ")
}

// sortedProblems renders a whole problem set (for the accept note).
func sortedProblems(set map[problem]bool) []problem {
	out := make([]problem, 0, len(set))
	for p := range set {
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b problem) int {
		if c := strings.Compare(a.service, b.service); c != 0 {
			return c
		}
		return strings.Compare(string(a.kind), string(b.kind))
	})
	return out
}
