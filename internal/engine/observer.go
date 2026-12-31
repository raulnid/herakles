package engine

import (
	"crypto/x509"
	"time"

	"github.com/raulnid/herakles/internal/module"
)

type Status int

const (
	OK Status = iota
	Failed
	Skipped
)

func (s Status) String() string { return [...]string{"ok", "failed", "skipped"}[s] }

// StepReport describes one step. StepStart receives only the identity fields.
type StepReport struct {
	Target, Labor, Step, Description string
	N, Total                         int  // 1-based position in steps; 0 for finally steps
	Finally                          bool // part of the labor's finally block
	Optional                         bool
	Status                           Status
	Reason                           string // redacted error or skip reason
	Duration                         time.Duration
	TraceID                          string   // W3C trace id shared by the labor run
	Needs                            []string // variables the step reads
	Captured                         []string // variables the step set; names only, never values
	Phases                           map[string]time.Duration
	Transfers                        []module.Transfer
	Cert                             *x509.Certificate // of the server chain, the first to expire; nil without TLS
}

type LaborReport struct {
	Target, Labor string
	Status        Status
	FailedStep    string // the required step that failed the labor
	Reason        string
	Duration      time.Duration
	Steps         []string // every step name, steps then finally
}

type CycleReport struct {
	Target   string
	OK       bool
	Err      error // variable resolution error, if any
	Duration time.Duration
	// ClientCert is the target's mTLS client certificate as loaded this cycle, or nil.
	ClientCert *x509.Certificate
	// Interrupted by a shutdown before every step ran: neither passed nor failed.
	Interrupted bool
}

// Observer receives engine events. Implementations must be safe for
// concurrent use: targets run in parallel.
type Observer interface {
	StepStart(StepReport)
	StepEnd(StepReport)
	LaborEnd(LaborReport)
	CycleEnd(CycleReport)
}

// Observers fans events out to several observers.
type Observers []Observer

func (os Observers) StepStart(r StepReport) {
	for _, o := range os {
		o.StepStart(r)
	}
}

func (os Observers) StepEnd(r StepReport) {
	for _, o := range os {
		o.StepEnd(r)
	}
}

func (os Observers) LaborEnd(r LaborReport) {
	for _, o := range os {
		o.LaborEnd(r)
	}
}

func (os Observers) CycleEnd(r CycleReport) {
	for _, o := range os {
		o.CycleEnd(r)
	}
}
