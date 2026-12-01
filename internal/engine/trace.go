package engine

import "triggerdb/internal/model"

// Trace is the ordered, depth-first record of everything that happened while
// executing one top-level statement. Steps carry parent links and tree levels
// so the web UI can render the whole chain reaction.
type Trace struct {
	Steps []*Step `json:"steps"`
}

type StepKind string

const (
	StepStatement StepKind = "statement" // a statement frame (user or trigger body)
	StepTrigger   StepKind = "trigger"   // a trigger firing (or evaluated)
	StepSkip      StepKind = "skip"      // trigger skipped (OF / WHEN)
	StepChange    StepKind = "change"    // one row inserted/updated/deleted
	StepTruncate  StepKind = "truncate"  // table cleared
	StepNote      StepKind = "note"
	StepError     StepKind = "error"
	StepResult    StepKind = "result"
)

type Step struct {
	Seq       int      `json:"seq"`
	ParentSeq int      `json:"parentSeq"`
	Level     int      `json:"level"` // tree indentation (0 = root statement)
	Layer     int      `json:"layer"` // statement-frame depth (root = 1)
	Kind      StepKind `json:"kind"`
	Title     string   `json:"title"`
	Detail    string   `json:"detail,omitempty"`
	Status    string   `json:"status,omitempty"` // ok | skipped | error

	// statement nodes
	SQL      string `json:"sql,omitempty"`
	Op       string `json:"op,omitempty"`
	Table    string `json:"table,omitempty"`
	Source   string `json:"source,omitempty"` // user | trigger
	Affected int    `json:"affected,omitempty"`

	// trigger nodes
	Trigger    string   `json:"trigger,omitempty"`
	Phase      string   `json:"phase,omitempty"`
	Event      string   `json:"event,omitempty"`
	Order      int      `json:"order,omitempty"`
	Columns    []string `json:"columns,omitempty"`
	When       string   `json:"when,omitempty"`
	Fired      bool     `json:"fired,omitempty"`
	SkipReason string   `json:"skipReason,omitempty"`

	// row change nodes
	RID int64          `json:"rid,omitempty"`
	Old map[string]any `json:"old,omitempty"`
	New map[string]any `json:"new,omitempty"`

	// truncate node
	Removed []map[string]any `json:"removed,omitempty"`

	// error node
	Error *model.ChainError `json:"error,omitempty"`

	// result node
	Outcome string `json:"outcome,omitempty"`
}

func (t *Trace) add(s *Step) *Step {
	s.Seq = len(t.Steps) + 1
	t.Steps = append(t.Steps, s)
	return s
}
