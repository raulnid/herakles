package junit

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/raulnid/herakles/internal/engine"
)

type parsed struct {
	Tests   int `xml:"tests,attr"`
	Skipped int `xml:"skipped,attr"`
	Suites  []struct {
		Name  string `xml:"name,attr"`
		Tests int    `xml:"tests,attr"`
		Cases []struct {
			Name    string    `xml:"name,attr"`
			Class   string    `xml:"classname,attr"`
			Failure *struct{} `xml:"failure"`
			Skipped *struct {
				Message string `xml:"message,attr"`
			} `xml:"skipped"`
		} `xml:"testcase"`
	} `xml:"testsuite"`
}

func parse(t *testing.T, r *Report) parsed {
	t.Helper()
	var buf bytes.Buffer
	if err := r.Write(&buf); err != nil {
		t.Fatal(err)
	}
	var doc parsed
	if err := xml.Unmarshal(buf.Bytes(), &doc); err != nil {
		t.Fatalf("invalid XML: %v\n%s", err, buf.String())
	}
	return doc
}

// "skipped, or its labor was skipped: <skipped> with the reason", also for the
// labors an interrupted run never started. They used to vanish, and a report
// with fewer tests looks green.
func TestLaborsNeverStartedAreReported(t *testing.T) {
	r := &Report{}
	r.StepEnd(engine.StepReport{Target: "dev", Labor: "running", Step: "slow", Status: engine.Skipped, Reason: "shutting down"})
	r.LaborEnd(engine.LaborReport{Target: "dev", Labor: "running", Status: engine.Skipped, Reason: "shutting down", Steps: []string{"slow"}})
	r.LaborEnd(engine.LaborReport{Target: "dev", Labor: "next", Status: engine.Skipped, Reason: "shutting down", Steps: []string{"a", "b"}})
	doc := parse(t, r)
	if doc.Tests != 3 || doc.Skipped != 3 || len(doc.Suites) != 2 {
		t.Fatalf("got %+v, want the 3 steps, each once", doc)
	}
	for _, c := range doc.Suites[1].Cases {
		if c.Skipped == nil || c.Skipped.Message != "shutting down" {
			t.Errorf("%s: %+v", c.Name, c)
		}
	}
}

// Names are free text, slashes included.
func TestNamesWithSlashesDoNotShareASuite(t *testing.T) {
	r := &Report{}
	r.StepEnd(engine.StepReport{Target: "eu/prod", Labor: "login", Step: "one"})
	r.StepEnd(engine.StepReport{Target: "eu", Labor: "prod/login", Step: "two", Status: engine.Failed})
	doc := parse(t, r)
	if len(doc.Suites) != 2 || doc.Suites[0].Tests != 1 || doc.Suites[1].Tests != 1 {
		t.Errorf("got %+v, want one suite each", doc)
	}
}

func TestReportSurvivesAnyText(t *testing.T) {
	const nasty = "a<b>&\"'\x00\x1b[31m\xff\ufffe ]]> é"
	r := &Report{}
	r.StepEnd(engine.StepReport{Target: nasty, Labor: nasty, Step: nasty, Status: engine.Failed, Reason: nasty})
	r.CycleEnd(engine.CycleReport{Target: nasty, Err: errors.New(nasty)})
	doc := parse(t, r)
	if doc.Tests != 2 || !strings.HasPrefix(doc.Suites[0].Cases[0].Name, `a<b>&"'`) {
		t.Errorf("got %+v", doc)
	}
}

func TestEmptyReport(t *testing.T) {
	if doc := parse(t, &Report{}); doc.Tests != 0 || len(doc.Suites) != 0 {
		t.Errorf("got %+v", doc)
	}
}

func TestTargetsReportInParallel(t *testing.T) {
	r := &Report{}
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			target := fmt.Sprint("t", i)
			for range 20 {
				r.StepEnd(engine.StepReport{Target: target, Labor: "l", Step: "s"})
			}
			r.LaborEnd(engine.LaborReport{Target: target, Labor: "l"})
			r.CycleEnd(engine.CycleReport{Target: target, OK: true})
		})
	}
	wg.Wait()
	if doc := parse(t, r); doc.Tests != 160 || len(doc.Suites) != 8 {
		t.Errorf("%d tests in %d suites", doc.Tests, len(doc.Suites))
	}
}

type failingWriter struct{ left int }

func (w *failingWriter) Write(b []byte) (int, error) {
	if w.left -= len(b); w.left < 0 {
		return 0, errors.New("disk full")
	}
	return len(b), nil
}

func TestWriteErrorIsReported(t *testing.T) {
	r := &Report{}
	r.StepEnd(engine.StepReport{Target: "dev", Labor: "l", Step: "s"})
	var whole bytes.Buffer
	_ = r.Write(&whole)
	for _, room := range []int{0, len(xml.Header), whole.Len() - 1} {
		if err := r.Write(&failingWriter{left: room}); err == nil {
			t.Errorf("room for %d of %d bytes: a cut report must be an error", room, whole.Len())
		}
	}
}
