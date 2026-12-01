// Package engine is the production execution layer: in-memory relational
// tables, the four-phase trigger engine, full chain tracing and
// snapshot-based rollback. It is driven by the shared lang parser.
package engine

import (
	"fmt"
	"sync"

	"triggerdb/internal/lang"
	"triggerdb/internal/model"
)

// CommitLog is the persistence sink (WAL). One record per committed top-level
// statement.
type CommitLog interface {
	AppendSQL(sql string) error
}

// Trigger is a stored trigger with its monotonic creation id.
type Trigger struct {
	ID  int64
	Def *lang.CreateTriggerStmt
}

// DB is the whole database. All public methods serialize on mu; a single
// ExecuteOne/ExecuteScript runs one top-level transaction end to end.
type DB struct {
	mu         sync.Mutex
	cfg        model.Config
	tables     map[string]*model.Table
	tableOrder []string
	triggers   []*Trigger
	trigSeq    int64
	log        CommitLog
}

func New(cfg model.Config) *DB {
	return &DB{
		cfg:    cfg.WithDefaults(),
		tables: map[string]*model.Table{},
	}
}

func (d *DB) SetConfig(cfg model.Config) {
	d.mu.Lock()
	d.cfg = cfg.WithDefaults()
	d.mu.Unlock()
}

func (d *DB) Config() model.Config {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.cfg
}

func (d *DB) SetCommitLog(l CommitLog) {
	d.mu.Lock()
	d.log = l
	d.mu.Unlock()
}

// ResetState drops all tables and triggers and resets the row-id sequence,
// keeping the current configuration. Used by the "reset demo" action.
func (d *DB) ResetState() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.tables = map[string]*model.Table{}
	d.tableOrder = nil
	d.triggers = nil
	d.trigSeq = 0
}

// Result is the outcome of one top-level statement.
type Result struct {
	SQL        string            `json:"sql"`
	OK         bool              `json:"ok"`
	Outcome    string            `json:"outcome"` // committed | rolled_back
	Trace      *Trace            `json:"trace"`
	Affected   int               `json:"affected,omitempty"`
	Columns    []string          `json:"columns,omitempty"`
	Rows       []map[string]any  `json:"rows,omitempty"`
	Error      *model.ChainError `json:"error,omitempty"`
	ParseError string            `json:"parseError,omitempty"`
}

// ExecuteOne parses and executes exactly one top-level statement.
func (d *DB) ExecuteOne(sql string) *Result {
	d.mu.Lock()
	defer d.mu.Unlock()
	parsed, err := lang.ParseScript(sql)
	if err != nil {
		return parseErrorResult(sql, err)
	}
	if len(parsed) != 1 {
		return parseErrorResult(sql, fmt.Errorf("期望一条语句，但解析出 %d 条；多条语句请使用脚本接口", len(parsed)))
	}
	return d.executeParsed(parsed[0], true)
}

// ExecuteScript parses and executes a script statement by statement, each as
// its own top-level transaction (and WAL record).
func (d *DB) ExecuteScript(sql string) []*Result {
	d.mu.Lock()
	defer d.mu.Unlock()
	parsed, err := lang.ParseScript(sql)
	if err != nil {
		return []*Result{parseErrorResult(sql, err)}
	}
	results := make([]*Result, 0, len(parsed))
	for _, ps := range parsed {
		results = append(results, d.executeParsed(ps, true))
	}
	return results
}

// ExecuteReplay replays one WAL record without appending to the log.
func (d *DB) ExecuteReplay(sql string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	parsed, err := lang.ParseScript(sql)
	if err != nil {
		return fmt.Errorf("WAL 记录解析失败: %w", err)
	}
	for _, ps := range parsed {
		res := d.executeParsed(ps, false)
		if !res.OK {
			if res.Error != nil {
				return fmt.Errorf("WAL 重放失败: %s", res.Error.Message)
			}
			return fmt.Errorf("WAL 重放失败: %s", res.ParseError)
		}
	}
	return nil
}

func parseErrorResult(sql string, err error) *Result {
	tr := &Trace{}
	tr.add(&Step{Kind: StepError, Level: 0, Title: "语句解析失败", Detail: err.Error(), Status: "error"})
	tr.add(&Step{Kind: StepResult, Level: 0, Outcome: "rolled_back", Title: "未执行，无需回滚"})
	return &Result{SQL: sql, OK: false, Outcome: "rolled_back", Trace: tr, ParseError: err.Error()}
}

// ---------- transaction snapshot / restore ----------

type snapshot struct {
	tables     map[string]*model.Table
	tableOrder []string
	triggers   []*Trigger
	trigSeq    int64
}

func (d *DB) takeSnapshot() *snapshot {
	ts := make(map[string]*model.Table, len(d.tables))
	for name, t := range d.tables {
		cp := &model.Table{
			Name:    t.Name,
			Columns: append([]model.Column(nil), t.Columns...),
			NextRID: t.NextRID,
		}
		for _, r := range t.Rows {
			cp.Rows = append(cp.Rows, r.Copy())
		}
		ts[name] = cp
	}
	trs := make([]*Trigger, len(d.triggers))
	copy(trs, d.triggers) // Def AST is treated as immutable after creation
	return &snapshot{
		tables:     ts,
		tableOrder: append([]string(nil), d.tableOrder...),
		triggers:   trs,
		trigSeq:    d.trigSeq,
	}
}

func (d *DB) restore(s *snapshot) {
	d.tables = s.tables
	d.tableOrder = s.tableOrder
	d.triggers = s.triggers
	d.trigSeq = s.trigSeq
}

// executeParsed runs one already-parsed statement inside a transaction.
// The caller holds d.mu.
func (d *DB) executeParsed(ps lang.ParsedStmt, persist bool) *Result {
	snap := d.takeSnapshot()
	r := &run{db: d, trace: &Trace{}}
	root := r.trace.add(&Step{
		Kind:   StepStatement,
		Level:  0,
		Layer:  1,
		Seq:    1,
		SQL:    ps.Text,
		Source: "user",
		Op:     opName(ps.Stmt),
		Table:  tableNameOf(ps.Stmt),
		Title:  rootTitle(ps.Stmt),
	})
	r.chain = append(r.chain, model.ChainLink{Kind: "user-stmt", Layer: 1, Statement: ps.Text})

	affected, cols, rows, ce := r.dispatchTop(root, ps.Text, ps.Stmt)
	r.chain = r.chain[:0] // top link no longer needed

	res := &Result{SQL: ps.Text, Trace: r.trace, Columns: cols, Rows: rows}
	if ce != nil {
		d.restore(snap)
		res.OK = false
		res.Outcome = "rolled_back"
		res.Error = ce
		r.trace.add(&Step{Kind: StepError, Level: 0, Title: "执行失败，整条语句已回滚", Detail: ce.Message, Error: ce, Status: "error"})
		r.trace.add(&Step{Kind: StepResult, Level: 0, Outcome: "rolled_back", Title: "事务回滚：所有改动（含连锁触发器）已撤销"})
		return res
	}
	res.OK = true
	res.Outcome = "committed"
	res.Affected = affected
	r.trace.add(&Step{Kind: StepResult, Level: 0, Outcome: "committed", Title: fmt.Sprintf("提交成功，直接影响 %d 行", affected)})
	if persist && d.log != nil {
		if err := d.log.AppendSQL(ps.Text); err != nil {
			// Persistence failure is serious: roll back the memory state too
			// so memory and log never diverge silently.
			d.restore(snap)
			res.OK = false
			res.Outcome = "rolled_back"
			res.Error = &model.ChainError{Message: fmt.Sprintf("持久化日志写入失败: %v", err), Chain: r.chainCopy()}
			r.trace.add(&Step{Kind: StepError, Level: 0, Title: "WAL 写入失败，已回滚", Error: res.Error, Status: "error"})
			r.trace.add(&Step{Kind: StepResult, Level: 0, Outcome: "rolled_back", Title: "事务回滚"})
		}
	}
	return res
}

// ---------- state DTOs for the web UI / diff ----------

type RowDTO struct {
	RID  int64          `json:"rid"`
	Vals map[string]any `json:"vals"`
}

type TableDTO struct {
	Name    string         `json:"name"`
	Columns []model.Column `json:"columns"`
	Rows    []RowDTO       `json:"rows"`
}

type TriggerBodyDTO struct {
	Text string `json:"text"`
}

type TriggerDTO struct {
	ID      int64            `json:"id"`
	Name    string           `json:"name"`
	Order   int              `json:"order"`
	Phase   string           `json:"phase"`
	Event   string           `json:"event"`
	Table   string           `json:"table"`
	Columns []string         `json:"columns"`
	When    string           `json:"when"`
	Body    []TriggerBodyDTO `json:"body"`
}

type StateDTO struct {
	Config   model.Config `json:"config"`
	Tables   []TableDTO   `json:"tables"`
	Triggers []TriggerDTO `json:"triggers"`
}

// State returns a JSON-friendly snapshot of the whole database.
func (d *DB) State() StateDTO {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.stateLocked()
}

func (d *DB) stateLocked() StateDTO {
	st := StateDTO{Config: d.cfg}
	for _, name := range d.tableOrder {
		t := d.tables[name]
		td := TableDTO{Name: t.Name, Columns: append([]model.Column(nil), t.Columns...), Rows: []RowDTO{}}
		for _, r := range t.Rows {
			td.Rows = append(td.Rows, RowDTO{RID: r.RID, Vals: mapCopy(r.Vals)})
		}
		st.Tables = append(st.Tables, td)
	}
	for _, tr := range d.triggers {
		dto := TriggerDTO{
			ID: tr.ID, Name: tr.Def.Name, Order: tr.Def.Order,
			Phase: string(tr.Def.Phase), Event: string(tr.Def.Event),
			Table: tr.Def.Table, Columns: append([]string(nil), tr.Def.Columns...),
			When: tr.Def.WhenText,
		}
		for _, b := range tr.Def.Body {
			dto.Body = append(dto.Body, TriggerBodyDTO{Text: b.Text})
		}
		st.Triggers = append(st.Triggers, dto)
	}
	return st
}

// DumpCanonical returns canonical per-table row strings for differential
// comparison. Tables are keyed by normalized name.
func (d *DB) DumpCanonical() map[string][]string {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := map[string][]string{}
	for name, t := range d.tables {
		lines := make([]string, 0, len(t.Rows))
		for _, r := range t.Rows {
			lines = append(lines, model.CanonRow(t.Columns, r))
		}
		out[name] = lines
	}
	return out
}

// TriggerCount is used by tests/harness.
func (d *DB) TriggerCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.triggers)
}

func mapCopy(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func copyMap(m map[string]any) map[string]any { return mapCopy(m) }

func copyRows(rows []*model.Row) []*model.Row {
	out := make([]*model.Row, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.Copy())
	}
	return out
}

func rowByRID(t *model.Table, rid int64) *model.Row {
	for _, r := range t.Rows {
		if r.RID == rid {
			return r
		}
	}
	return nil
}

func colTypeOf(t *model.Table, name string) (model.ColType, bool) {
	n := norm(name)
	for _, c := range t.Columns {
		if c.Name == n {
			return c.Type, true
		}
	}
	return "", false
}
