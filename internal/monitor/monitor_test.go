package monitor

import (
	"context"
	"io"
	"log/slog"
	"slices"
	"testing"

	"github.com/doctorniz/susana/internal/integration"
	"github.com/doctorniz/susana/internal/notify"
)

type fakeApp struct{ status integration.Status }

func (f *fakeApp) Name() string { return "app" }
func (f *fakeApp) Kind() string { return "fake" }
func (f *fakeApp) Check(context.Context) []integration.Result {
	return []integration.Result{{Check: "c", Status: f.status, Summary: string(f.status)}}
}

type fakeNotifier struct{ got []notify.Message }

func (f *fakeNotifier) Name() string                  { return "fake" }
func (f *fakeNotifier) MinStatus() integration.Status { return integration.StatusWarning }
func (f *fakeNotifier) Send(_ context.Context, m notify.Message) error {
	f.got = append(f.got, m)
	return nil
}

func TestNotifiesOnChangeOnly(t *testing.T) {
	app := &fakeApp{status: integration.StatusOK}
	n := &fakeNotifier{}
	m := New([]integration.Integration{app}, []notify.Notifier{n}, nil, 0, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx := context.Background()

	m.RunOnce(ctx) // healthy start: silent
	m.RunOnce(ctx) // unchanged: silent
	app.status = integration.StatusCritical
	m.RunOnce(ctx) // down: alert
	m.RunOnce(ctx) // still down: silent
	app.status = integration.StatusOK
	m.RunOnce(ctx) // recovered: notice

	if len(n.got) != 2 {
		t.Fatalf("got %d messages, want 2: %+v", len(n.got), n.got)
	}
	ev := m.Events("", 0)
	if len(ev) != 2 || ev[0].To != integration.StatusOK || ev[1].To != integration.StatusCritical {
		t.Errorf("events = %+v", ev)
	}
	if sum := m.Summarize(); sum.Overall != integration.StatusOK || sum.Apps != 1 {
		t.Errorf("summary = %+v", sum)
	}
	if n.got[0].Status != integration.StatusCritical || n.got[1].Status != integration.StatusOK {
		t.Errorf("unexpected messages: %+v", n.got)
	}
}

type listApp struct{ results []integration.Result }

func (l *listApp) Name() string                               { return "app" }
func (l *listApp) Kind() string                               { return "fake" }
func (l *listApp) Check(context.Context) []integration.Result { return l.results }

func TestClearedCheckRecovers(t *testing.T) {
	up := integration.Result{Check: "reachable", Status: integration.StatusOK, Summary: "app is responding"}
	down := integration.Result{Check: "reachable", Status: integration.StatusCritical, Summary: "app is not responding"}.Partial()
	warn := integration.Result{Check: "health:x", Status: integration.StatusWarning, Summary: "indexer failing"}

	app := &listApp{}
	n := &fakeNotifier{}
	m := New([]integration.Integration{app}, []notify.Notifier{n}, nil, 0, slog.New(slog.NewTextHandler(io.Discard, nil)))
	run := func(want []string, results ...integration.Result) {
		t.Helper()
		n.got = nil
		app.results = results
		m.RunOnce(context.Background())
		var got []string
		for _, msg := range n.got {
			got = append(got, msg.Title)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("messages = %q, want %q", got, want)
		}
	}

	run([]string{"app: indexer failing"}, up, warn)
	// Unreachable: the warning is missing but not known to be fixed.
	run([]string{"app is not responding"}, down)
	run([]string{"Recovered: app is responding"}, up, warn)
	// Gone from a complete run: recovered, once.
	run([]string{"Recovered: app: indexer failing"}, up)
	run(nil, up)
	if ev := m.Events("", 1)[0]; ev.Check != "health:x" || ev.To != integration.StatusOK {
		t.Errorf("latest event = %+v", ev)
	}
	// Coming back alerts again.
	run([]string{"app: indexer failing"}, up, warn)
}

func TestClearedUnknownIsSilent(t *testing.T) {
	app := &listApp{results: []integration.Result{{Check: "resources", Status: integration.StatusUnknown, Summary: "could not list"}}}
	n := &fakeNotifier{}
	m := New([]integration.Integration{app}, []notify.Notifier{n}, nil, 0, slog.New(slog.NewTextHandler(io.Discard, nil)))
	m.RunOnce(context.Background())
	app.results = nil
	m.RunOnce(context.Background())
	if len(n.got) != 0 {
		t.Errorf("messages = %+v", n.got)
	}
}
