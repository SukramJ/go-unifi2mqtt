// SPDX-License-Identifier: MIT
// Copyright (C) 2026 The go-unifi2mqtt Authors.

package diag

import (
	"strings"
	"sync"
	"time"

	"github.com/SukramJ/go-bridgeui/diagreport"
)

// Attempt names one attempt to reach the console, for the diagnostic
// reports: the subject (Subject for the Integration API, ClassicSubject
// for the classic layer), the step (a poll loop's name, a classic
// capability), the identifiers the public variant hashes, and whether the
// attempt's first success is reported (Quiet: no).
type Attempt struct {
	Subject     string
	Step        string
	Identifiers []string
	// Quiet attempts report failures only: the loops beside the device
	// poll, whose first success would only repeat its start report.
	Quiet bool
	// Identify, when set, names further identifiers in a report that is
	// cut: what is known then, not when the attempt started.
	Identify func(*diagreport.Recorder)
}

// failHistory is the log before the first failed attempt of a run that a
// failure report starts with.
const failHistory = 30 * time.Second

// Attempts turns the attempts into connection reports: one for a step's
// first outcome (trigger "start", unless Quiet), and one when a run of
// failures reaches FailAfter ("failure"). The attempts of a failing step
// and the ordinary successes record nothing.
//
// Each subject and step is a run of its own, so one loop's failures do
// not end another's. A report's log is the subject's captured history
// since the run started — so the console's transport and clients log
// "subject": console and the classic layer's "subject": classic.
type Attempts struct {
	// Store receives the reports; nil records nothing.
	Store *diagreport.Store
	// FailAfter is how many failures in a row make a failure report;
	// below 1 means 1.
	FailAfter int
	// Attrs, when set, adds attributes to every report's step: the
	// console's version, a rate-limit hint.
	Attrs func() []diagreport.Attr
	// Now is the clock; nil means time.Now.
	Now func() time.Time

	mu    sync.Mutex
	steps map[string]*attemptState
}

type attemptState struct {
	// reported is set once the step has a report: the next one is not a
	// start report.
	reported bool
	// fails counts the failures in a row; failedAt is when the first of
	// them started.
	fails    int
	failedAt time.Time
	// failReported is set once the current run of failures has its report.
	failReported bool
}

func (a *Attempts) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

func (a *Attempts) state(key string) *attemptState {
	if a.steps == nil {
		a.steps = map[string]*attemptState{}
	}
	st, ok := a.steps[key]
	if !ok {
		st = &attemptState{}
		a.steps[key] = st
	}
	return st
}

// Attempt starts an attempt; the func it returns takes its outcome and
// the attributes its step reports.
func (a *Attempts) Attempt(at Attempt) func(err error, attrs ...diagreport.Attr) {
	start := a.now()
	return func(err error, attrs ...diagreport.Attr) {
		begin, ok := a.settle(at, start, err)
		if !ok || a.Store == nil {
			return
		}
		begin.Subject = at.Subject
		rec := a.Store.Begin(diagreport.KindConnection, begin)
		if ids := nonEmpty(at.Identifiers); len(ids) > 0 {
			rec.Identify("site", ids...)
		}
		if at.Identify != nil {
			at.Identify(rec)
		}
		all := []diagreport.Attr{{Key: "duration", Value: a.now().Sub(start).Round(time.Millisecond).String()}}
		if a.Attrs != nil {
			all = append(all, a.Attrs()...)
		}
		st := rec.Step(at.Step, append(all, attrs...)...)
		st.End(err)
		rec.Finish(err)
	}
}

// settle records err's outcome for at and says whether it gets a report,
// and how it begins.
func (a *Attempts) settle(at Attempt, start time.Time, err error) (diagreport.Begin, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	st := a.state(at.Subject + "/" + at.Step)
	if err == nil {
		first := !st.reported
		st.fails, st.failReported, st.reported = 0, false, true
		if first && !at.Quiet {
			return diagreport.Begin{Trigger: "start", History: a.now().Sub(start) + time.Second}, true
		}
		return diagreport.Begin{}, false
	}
	if st.fails == 0 {
		st.failedAt = start
	}
	st.fails++
	if st.failReported || st.fails < max(a.FailAfter, 1) {
		return diagreport.Begin{}, false
	}
	trigger := "failure"
	if !st.reported && !at.Quiet {
		trigger = "start"
	}
	st.failReported, st.reported = true, true
	return diagreport.Begin{Trigger: trigger, History: a.now().Sub(st.failedAt) + failHistory, KeepLog: true}, true
}

// nonEmpty drops empty identifiers.
func nonEmpty(ids []string) []string {
	out := ids[:0:0]
	for _, id := range ids {
		if strings.TrimSpace(id) != "" {
			out = append(out, id)
		}
	}
	return out
}
