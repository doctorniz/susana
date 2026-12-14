// Package monitor runs every integration on a schedule, keeps the latest
// results, and notifies when a check changes state.
package monitor

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/doctorniz/susana/internal/integration"
	"github.com/doctorniz/susana/internal/llm"
	"github.com/doctorniz/susana/internal/notify"
)

// AppState is the latest view of one integration instance.
type AppState struct {
	Name    string               `json:"name"`
	Kind    string               `json:"kind"`
	Status  integration.Status   `json:"status"`
	Results []integration.Result `json:"results"`
}

// Event is one state change of one check.
type Event struct {
	Time    time.Time          `json:"time"`
	App     string             `json:"app"`
	Check   string             `json:"check"`
	From    integration.Status `json:"from,omitempty"`
	To      integration.Status `json:"to"`
	Summary string             `json:"summary"`
}

const maxEvents = 500

type Monitor struct {
	apps      []integration.Integration
	notifiers []notify.Notifier
	llm       llm.Provider
	interval  time.Duration
	log       *slog.Logger

	mu     sync.RWMutex
	state  map[string]AppState
	last   map[string]map[string]integration.Result // app, then check
	events []Event                                  // oldest first, capped at maxEvents
	primed bool
}

func New(apps []integration.Integration, notifiers []notify.Notifier, p llm.Provider, interval time.Duration, log *slog.Logger) *Monitor {
	return &Monitor{
		apps: apps, notifiers: notifiers, llm: p, interval: interval, log: log,
		state: map[string]AppState{}, last: map[string]map[string]integration.Result{},
	}
}

// Run checks everything now, then on every interval until ctx ends.
func (m *Monitor) Run(ctx context.Context) {
	t := time.NewTicker(m.interval)
	defer t.Stop()
	for {
		m.RunOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// RunOnce runs every check once and sends notifications for changes.
func (m *Monitor) RunOnce(ctx context.Context) {
	var wg sync.WaitGroup
	states := make([]AppState, len(m.apps))
	for i, app := range m.apps {
		wg.Add(1)
		go func(i int, app integration.Integration) {
			defer wg.Done()
			cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			res := app.Check(cctx)
			worst := integration.StatusOK
			for _, r := range res {
				if r.Status.Severity() > worst.Severity() {
					worst = r.Status
				}
			}
			states[i] = AppState{Name: app.Name(), Kind: app.Kind(), Status: worst, Results: res}
		}(i, app)
	}
	wg.Wait()

	var changes []notify.Message
	m.mu.Lock()
	for _, s := range states {
		m.state[s.Name] = s
		last := m.last[s.Name]
		if last == nil {
			last = map[string]integration.Result{}
			m.last[s.Name] = last
		}
		current := map[string]bool{}
		complete := true
		for _, r := range s.Results {
			current[r.Check] = true
			complete = complete && !r.Incomplete
			before, seen := last[r.Check]
			prev := before.Status
			last[r.Check] = r
			if prev == r.Status {
				continue
			}
			if seen || r.Status != integration.StatusOK {
				m.record(Event{Time: r.CheckedAt, App: s.Name, Check: r.Check, From: prev, To: r.Status, Summary: r.Summary})
			}
			// On the first run only report problems, not "everything is fine".
			if (!seen || !m.primed) && r.Status == integration.StatusOK {
				continue
			}
			title := alertTitle(s.Name, r.Summary)
			if r.Status == integration.StatusOK {
				title = "Recovered: " + title
			}
			changes = append(changes, notify.Message{Title: title, Body: r.Detail, Status: r.Status})
		}
		if complete {
			changes = append(changes, m.clear(s.Name, current)...)
		}
	}
	m.primed = true
	m.mu.Unlock()

	for _, c := range changes {
		if c.Status != integration.StatusOK && m.llm != nil {
			if why, err := m.explain(ctx, c); err != nil {
				m.log.Warn("llm explain failed", "err", err)
			} else if why != "" {
				c.Body = strings.TrimSpace(c.Body + "\n\n" + why)
			}
		}
		m.send(ctx, c)
	}
}

// clear forgets the checks of app that a complete run no longer reports, such
// as a warning that left an app's health page, and returns their recovery
// notices. Callers hold m.mu.
func (m *Monitor) clear(app string, current map[string]bool) []notify.Message {
	var gone []string
	for check := range m.last[app] {
		if !current[check] {
			gone = append(gone, check)
		}
	}
	sort.Strings(gone)

	var out []notify.Message
	for _, check := range gone {
		r := m.last[app][check]
		delete(m.last[app], check)
		if r.Status == integration.StatusOK {
			continue
		}
		m.record(Event{Time: time.Now(), App: app, Check: check, From: r.Status, To: integration.StatusOK, Summary: "cleared: " + r.Summary})
		// An "unknown" was never alerted, so it needs no recovery notice.
		if r.Status.Severity() < integration.StatusWarning.Severity() {
			continue
		}
		out = append(out, notify.Message{Title: "Recovered: " + alertTitle(app, r.Summary), Body: "No longer reported.", Status: integration.StatusOK})
	}
	return out
}

// record appends an event, dropping the oldest past maxEvents. Callers hold m.mu.
func (m *Monitor) record(e Event) {
	m.events = append(m.events, e)
	if len(m.events) > maxEvents {
		m.events = m.events[len(m.events)-maxEvents:]
	}
}

func alertTitle(app, summary string) string {
	if strings.HasPrefix(summary, app) {
		return summary
	}
	return app + ": " + summary
}

func (m *Monitor) explain(ctx context.Context, c notify.Message) (string, error) {
	var sb strings.Builder
	fmt.Fprintf(&sb, "Alert:\n<data>%s\n%s</data>\n\nOther apps right now:\n<data>\n", c.Title, c.Body)
	for _, s := range m.Snapshot() {
		fmt.Fprintf(&sb, "- %s (%s): %s\n", s.Name, s.Kind, s.Status)
	}
	sb.WriteString("</data>")
	cctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	return m.llm.Complete(cctx, llm.ExplainPrompt, sb.String())
}

func (m *Monitor) send(ctx context.Context, c notify.Message) {
	for _, n := range m.notifiers {
		// Recoveries go to every channel; problems only at or above its level.
		if c.Status != integration.StatusOK && c.Status.Severity() < n.MinStatus().Severity() {
			continue
		}
		if err := n.Send(ctx, c); err != nil {
			m.log.Warn("notify failed", "channel", n.Name(), "err", err)
		}
	}
	m.log.Info("state change", "title", c.Title, "status", c.Status)
}

// Snapshot returns the latest state of every app, worst first.
func (m *Monitor) Snapshot() []AppState {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]AppState, 0, len(m.state))
	for _, s := range m.state {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool {
		if a, b := out[i].Status.Severity(), out[j].Status.Severity(); a != b {
			return a > b
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// App returns the latest state of one app by name.
func (m *Monitor) App(name string) (AppState, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	s, ok := m.state[name]
	return s, ok
}

// Events returns up to limit state changes, newest first, optionally for one app.
func (m *Monitor) Events(app string, limit int) []Event {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if limit <= 0 || limit > maxEvents {
		limit = maxEvents
	}
	out := []Event{}
	for i := len(m.events) - 1; i >= 0 && len(out) < limit; i-- {
		if app == "" || m.events[i].App == app {
			out = append(out, m.events[i])
		}
	}
	return out
}

// Summary counts apps by status.
type Summary struct {
	Overall  integration.Status         `json:"overall"`
	Apps     int                        `json:"apps"`
	ByStatus map[integration.Status]int `json:"by_status"`
	Problems []AppState                 `json:"problems"`
}

// Summarize returns overall health and every app that is not OK.
func (m *Monitor) Summarize() Summary {
	snap := m.Snapshot()
	sum := Summary{Overall: integration.StatusOK, Apps: len(snap), ByStatus: map[integration.Status]int{}, Problems: []AppState{}}
	for _, s := range snap {
		sum.ByStatus[s.Status]++
		if s.Status.Severity() > sum.Overall.Severity() {
			sum.Overall = s.Status
		}
		if s.Status != integration.StatusOK {
			sum.Problems = append(sum.Problems, s)
		}
	}
	return sum
}
