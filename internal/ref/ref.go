// Package ref's executor: a literal, step-by-step simulation of SPEC.md.
// It intentionally uses simple mutable maps and explicit phase loops so the
// differential harness can treat it as an independent oracle.
package ref

import (
	"fmt"
	"sort"
	"strings"

	"triggerdb/internal/lang"
	"triggerdb/internal/model"
)

type RTable struct {
	name    string
	cols    []model.Column
	rows    []*model.Row
	nextRID int64
}

type RTrigger struct {
	id  int64
	def *lang.CreateTriggerStmt
}

type DB struct {
	cfg      model.Config
	tables   map[string]*RTable
	order    []string
	triggers []*RTrigger
	trigSeq  int64
}

func New(cfg model.Config) *DB {
	return &DB{cfg: cfg.WithDefaults(), tables: map[string]*RTable{}}
}

type Outcome struct {
	OK       bool
	Affected int
	Err      *model.ChainError
}

type rSnapshot struct {
	tables   map[string]*RTable
	order    []string
	triggers []*RTrigger
	trigSeq  int64
}

func (d *DB) snapshot() *rSnapshot {
	ts := map[string]*RTable{}
	for n, t := range d.tables {
		cp := &RTable{name: t.name, cols: append([]model.Column(nil), t.cols...), nextRID: t.nextRID}
		for _, r := range t.rows {
			cp.rows = append(cp.rows, r.Copy())
		}
		ts[n] = cp
	}
	trs := make([]*RTrigger, len(d.triggers))
	copy(trs, d.triggers)
	return &rSnapshot{tables: ts, order: append([]string(nil), d.order...), triggers: trs, trigSeq: d.trigSeq}
}

func (d *DB) restore(s *rSnapshot) {
	d.tables = s.tables
	d.order = s.order
	d.triggers = s.triggers
	d.trigSeq = s.trigSeq
}

func (d *DB) TriggerCount() int { return len(d.triggers) }

func (d *DB) DumpCanonical() map[string][]string {
	out := map[string][]string{}
	for n, t := range d.tables {
		lines := make([]string, 0, len(t.rows))
		for _, r := range t.rows {
			lines = append(lines, model.CanonRow(t.cols, r))
		}
		out[n] = lines
	}
	return out
}

// machine carries the causal chain for one top-level statement.
type machine struct {
	db    *DB
	chain []model.ChainLink
	work  int
}

func (m *machine) push(l model.ChainLink) { m.chain = append(m.chain, l) }
func (m *machine) pop() {
	if len(m.chain) > 0 {
		m.chain = m.chain[:len(m.chain)-1]
	}
}
func (m *machine) copyChain() []model.ChainLink {
	return append([]model.ChainLink(nil), m.chain...)
}
func (m *machine) errf(format string, args ...any) *model.ChainError {
	return &model.ChainError{Message: fmt.Sprintf(format, args...), Chain: m.copyChain()}
}

// tickWork mirrors the engine's work budget exactly.
func (m *machine) tickWork(what string) *model.ChainError {
	m.work++
	if m.work > m.db.cfg.MaxWork {
		m.push(model.ChainLink{Kind: "budget", Note: fmt.Sprintf("执行步数预算 %d 已耗尽（%s）", m.db.cfg.MaxWork, what)})
		return &model.ChainError{
			Message:        fmt.Sprintf("执行步数超过上限 %d，整条语句已回滚（最近动作: %s）", m.db.cfg.MaxWork, what),
			Chain:          m.copyChain(),
			BudgetExceeded: true,
			Limit:          m.db.cfg.MaxWork,
			WorkUsed:       m.work,
		}
	}
	return nil
}

// ExecOne runs one statement against the reference DB with full rollback.
func (d *DB) ExecOne(sql string) *Outcome {
	parsed, perr := lang.ParseScript(sql)
	if perr != nil {
		return &Outcome{OK: false, Err: &model.ChainError{Message: "解析失败: " + perr.Error()}}
	}
	if len(parsed) != 1 {
		return &Outcome{OK: false, Err: &model.ChainError{Message: fmt.Sprintf("期望一条语句，得到 %d 条", len(parsed))}}
	}
	snap := d.snapshot()
	m := &machine{db: d}
	m.push(model.ChainLink{Kind: "user-stmt", Layer: 1, Statement: sql})
	affected, ce := m.runRoot(parsed[0].Stmt, sql)
	if ce != nil {
		d.restore(snap)
		return &Outcome{OK: false, Err: ce}
	}
	return &Outcome{OK: true, Affected: affected}
}

type rBinding struct {
	table     string
	ownerCols []string
	before    []map[string]any
	oldRow    map[string]any
	newRow    map[string]any
	transOld  []map[string]any
	transNew  []map[string]any
	rid       int64
}

type rRec struct {
	rid int64
	old map[string]any
	new map[string]any
}

// frame is one statement execution.
type frame struct {
	m        *machine
	depth    int
	text     string
	bind     *rBinding
	t        *RTable
	before   []*model.Row
	affected []rRec
}

func (m *machine) runRoot(st lang.Stmt, text string) (int, *model.ChainError) {
	switch s := st.(type) {
	case *lang.CreateTableStmt:
		return 0, m.createTable(s)
	case *lang.CreateTriggerStmt:
		return 0, m.createTrigger(s)
	case *lang.SelectStmt:
		_, _, ce := m.evalSelect(s, nil)
		return 0, ce
	case *lang.SignalStmt:
		return 0, m.errf("SIGNAL: %s", s.Message)
	default:
		f := &frame{m: m, depth: 1, text: text}
		if ce := f.exec(st); ce != nil {
			return 0, ce
		}
		return len(f.affected), nil
	}
}

func (f *frame) env(row map[string]any, table string) *rEnv {
	e := &rEnv{row: row, rowTable: table}
	if f.bind != nil {
		e.oldRow = f.bind.oldRow
		e.newRow = f.bind.newRow
	}
	return e
}

func (f *frame) trigEnv(oldRow, newRow map[string]any) *rEnv {
	row := newRow
	if row == nil {
		row = oldRow
	}
	return &rEnv{row: row, rowTable: f.t.name, oldRow: oldRow, newRow: newRow}
}

func (f *frame) exec(st lang.Stmt) *model.ChainError {
	switch s := st.(type) {
	case *lang.InsertStmt:
		return f.insert(s)
	case *lang.UpdateStmt:
		return f.update(s)
	case *lang.DeleteStmt:
		return f.delete(s)
	case *lang.TruncateStmt:
		return f.truncate(s)
	case *lang.SignalStmt:
		return f.m.errf("SIGNAL: %s", s.Message)
	case *lang.SelectStmt:
		_, _, ce := f.m.evalSelect(s, f.bind)
		return ce
	default:
		return f.m.errf("参照实现: 不支持的语句 %T", st)
	}
}

func (d *DB) table(name string) (*RTable, *model.ChainError) {
	t := d.tables[rNorm(name)]
	if t == nil {
		return nil, &model.ChainError{Message: fmt.Sprintf("表 %q 不存在", name)}
	}
	return t, nil
}

func (t *RTable) colType(name string) (model.ColType, bool) {
	n := rNorm(name)
	for _, c := range t.cols {
		if c.Name == n {
			return c.Type, true
		}
	}
	return "", false
}

func copyVals(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func copyRowsRef(rows []*model.Row) []*model.Row {
	out := make([]*model.Row, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.Copy())
	}
	return out
}

// ---------- DDL ----------

func (m *machine) createTable(s *lang.CreateTableStmt) *model.ChainError {
	name := rNorm(s.Name)
	if _, ok := m.db.tables[name]; ok {
		return m.errf("表 %q 已存在", s.Name)
	}
	if len(s.Cols) == 0 {
		return m.errf("建表 %s 至少需要一列", s.Name)
	}
	t := &RTable{name: name}
	seen := map[string]bool{}
	for _, cd := range s.Cols {
		cn := rNorm(cd.Name)
		if seen[cn] {
			return m.errf("列 %s 重复", cd.Name)
		}
		seen[cn] = true
		t.cols = append(t.cols, model.Column{Name: cn, Type: model.NormalizeType(cd.Type)})
	}
	m.db.tables[name] = t
	m.db.order = append(m.db.order, name)
	return nil
}

func (m *machine) createTrigger(s *lang.CreateTriggerStmt) *model.ChainError {
	name := rNorm(s.Name)
	for _, tr := range m.db.triggers {
		if rNorm(tr.def.Name) == name {
			return m.errf("触发器 %q 已存在", s.Name)
		}
	}
	t, ok := m.db.tables[rNorm(s.Table)]
	if !ok {
		return m.errf("触发器挂载表 %q 不存在", s.Table)
	}
	if s.Phase.RowLevel() && s.Event == lang.EvTruncate {
		return m.errf("TRUNCATE 无行级触发器")
	}
	if len(s.Columns) > 0 && s.Event != lang.EvUpdate {
		return m.errf("OF 仅用于 UPDATE")
	}
	if len(s.Columns) > 0 && !s.Phase.RowLevel() {
		return m.errf("OF 仅用于行级触发器")
	}
	for _, c := range s.Columns {
		if _, ok := t.colType(c); !ok {
			return m.errf("OF 列 %q 不存在", c)
		}
	}
	if s.When != nil && !s.Phase.RowLevel() {
		return m.errf("WHEN 仅用于行级触发器")
	}
	for i, bs := range s.Body {
		if ce := m.checkBody(bs.Stmt); ce != nil {
			return m.errf("触发器体第 %d 条非法: %s", i+1, ce.Message)
		}
	}
	m.db.trigSeq++
	m.db.triggers = append(m.db.triggers, &RTrigger{id: m.db.trigSeq, def: s})
	return nil
}

func (m *machine) checkBody(st lang.Stmt) *model.ChainError {
	switch s := st.(type) {
	case *lang.InsertStmt:
		t, ce := m.db.table(s.Table)
		if ce != nil {
			return ce
		}
		ncols := len(t.cols)
		if len(s.Columns) > 0 {
			ncols = len(s.Columns)
			for _, c := range s.Columns {
				if _, ok := t.colType(c); !ok {
					return m.errf("列 %s 不存在", c)
				}
			}
		}
		if s.Select != nil {
			if len(s.Select.Items) != ncols {
				return m.errf("INSERT...SELECT 列数不符")
			}
		} else if len(s.Values) != ncols {
			return m.errf("INSERT 值数不符")
		}
	case *lang.UpdateStmt:
		t, ce := m.db.table(s.Table)
		if ce != nil {
			return ce
		}
		for _, a := range s.Assigns {
			if _, ok := t.colType(a.Col); !ok {
				return m.errf("列 %s 不存在", a.Col)
			}
		}
	case *lang.DeleteStmt:
		if _, ce := m.db.table(s.Table); ce != nil {
			return ce
		}
	case *lang.TruncateStmt:
		if _, ce := m.db.table(s.Table); ce != nil {
			return ce
		}
	case *lang.SignalStmt:
	default:
		return m.errf("触发器体内不支持 %T", st)
	}
	return nil
}

// ---------- trigger ordering & firing ----------

func (f *frame) matching(phase lang.Phase, ev lang.Event) []*RTrigger {
	var list []*RTrigger
	for _, tr := range f.m.db.triggers {
		d := tr.def
		if rNorm(d.Table) == f.t.name && d.Phase == phase && d.Event == ev {
			list = append(list, tr)
		}
	}
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].def.Order != list[j].def.Order {
			return list[i].def.Order < list[j].def.Order
		}
		return list[i].id < list[j].id
	})
	return list
}

func (f *frame) fireStatement(phase lang.Phase, ev lang.Event) *model.ChainError {
	for _, tr := range f.matching(phase, ev) {
		if ce := f.m.tickWork("语句级触发器评估 " + tr.def.Name); ce != nil {
			return ce
		}
		bind := f.statementBinding()
		if ce := f.m.runTriggerBody(tr, bind, f.depth); ce != nil {
			return ce
		}
	}
	return nil
}

func (f *frame) fireRow(phase lang.Phase, ev lang.Event, rid int64, oldRow, newRow map[string]any, changed []string) *model.ChainError {
	for _, tr := range f.matching(phase, ev) {
		if ce := f.m.tickWork(fmt.Sprintf("行级触发器评估 %s（第 %d 行）", tr.def.Name, rid)); ce != nil {
			return ce
		}
		d := tr.def
		if len(d.Columns) > 0 {
			hit := false
			for _, c := range d.Columns {
				for _, cc := range changed {
					if rNorm(c) == cc {
						hit = true
					}
				}
			}
			if !hit {
				continue // skip: OF filter
			}
		}
		if d.When != nil {
			ok, err := rTruth(d.When, f.trigEnv(oldRow, newRow))
			if err != nil {
				return f.m.errf("触发器 %s WHEN 失败(第 %d 行): %v", d.Name, rid, err)
			}
			if !ok {
				continue // skip: WHEN false
			}
		}
		bind := &rBinding{table: f.t.name, ownerCols: f.ownerCols(), before: f.beforeMaps(),
			oldRow: oldRow, newRow: newRow, rid: rid}
		if oldRow != nil {
			bind.transOld = []map[string]any{oldRow}
		}
		if newRow != nil {
			bind.transNew = []map[string]any{newRow}
		}
		if ce := f.m.runTriggerBody(tr, bind, f.depth); ce != nil {
			return ce
		}
	}
	return nil
}

func (f *frame) ownerCols() []string {
	out := make([]string, 0, len(f.t.cols))
	for _, c := range f.t.cols {
		out = append(out, c.Name)
	}
	return out
}

func (f *frame) beforeMaps() []map[string]any {
	out := make([]map[string]any, 0, len(f.before))
	for _, r := range f.before {
		out = append(out, copyVals(r.Vals))
	}
	return out
}

func (f *frame) statementBinding() *rBinding {
	b := &rBinding{table: f.t.name, ownerCols: f.ownerCols(), before: f.beforeMaps()}
	for _, rec := range f.affected {
		if rec.old != nil {
			b.transOld = append(b.transOld, rec.old)
		}
		if rec.new != nil {
			b.transNew = append(b.transNew, rec.new)
		}
	}
	return b
}

func (m *machine) runTriggerBody(tr *RTrigger, bind *rBinding, parentDepth int) *model.ChainError {
	d := tr.def
	m.push(model.ChainLink{Kind: "trigger", Layer: parentDepth, Trigger: d.Name,
		Phase: string(d.Phase), Event: string(d.Event), Table: d.Table, Order: d.Order,
		RID: bind.rid, Row: bind.oldRow})
	for i, bs := range d.Body {
		childDepth := parentDepth + 1
		if childDepth > m.db.cfg.MaxDepth {
			m.push(model.ChainLink{Kind: "depth", Layer: childDepth,
				Note: fmt.Sprintf("触发器 %s 第 %d 条语句进入第 %d 层超过上限 %d", d.Name, i+1, childDepth, m.db.cfg.MaxDepth)})
			return &model.ChainError{
				Message:       fmt.Sprintf("嵌套深度超过上限 %d：第 %d 层（触发器 %s）溢出", m.db.cfg.MaxDepth, childDepth, d.Name),
				Chain:         m.copyChain(),
				DepthExceeded: true,
				Limit:         m.db.cfg.MaxDepth,
				AtLayer:       childDepth,
			}
		}
		m.push(model.ChainLink{Kind: "trigger-stmt", Layer: childDepth, Statement: bs.Text})
		cf := &frame{m: m, depth: childDepth, text: bs.Text, bind: bind}
		ce := cf.exec(bs.Stmt)
		m.pop()
		if ce != nil {
			return ce
		}
	}
	m.pop()
	return nil
}

// ---------- INSERT ----------

func (f *frame) insert(s *lang.InsertStmt) *model.ChainError {
	t, ce := f.m.db.table(s.Table)
	if ce != nil {
		return ce
	}
	f.t = t
	f.before = copyRowsRef(t.rows)

	cols := make([]string, 0, len(t.cols))
	if len(s.Columns) == 0 {
		for _, c := range t.cols {
			cols = append(cols, c.Name)
		}
	} else {
		for _, c := range s.Columns {
			cn := rNorm(c)
			if _, ok := t.colType(cn); !ok {
				return f.m.errf("INSERT 列 %s 不存在", c)
			}
			cols = append(cols, cn)
		}
	}

	var plans [][]any
	if s.Select != nil {
		_, projected, ce := f.m.evalSelect(s.Select, f.bind)
		if ce != nil {
			return ce
		}
		if len(projected) > 0 && len(projected[0]) != len(cols) {
			return f.m.errf("INSERT...SELECT 列数不匹配")
		}
		plans = projected
	} else {
		if len(s.Values) != len(cols) {
			return f.m.errf("INSERT 值数 %d != 列数 %d", len(s.Values), len(cols))
		}
		vals := make([]any, 0, len(s.Values))
		for _, e := range s.Values {
			v, err := rEval(e, f.env(nil, t.name))
			if err != nil {
				return f.m.errf("INSERT 值求值失败: %v", err)
			}
			vals = append(vals, v)
		}
		plans = [][]any{vals}
	}

	if ce := f.fireStatement(lang.PhaseBeforeStmt, lang.EvInsert); ce != nil {
		return ce
	}
	for _, plan := range plans {
		vals := map[string]any{}
		for i, cn := range cols {
			ct, _ := t.colType(cn)
			cv, err := model.Coerce(plan[i], ct)
			if err != nil {
				return f.m.errf("INSERT 列 %s: %v", cn, err)
			}
			vals[cn] = cv
		}
		if ce := f.m.tickWork("插入一行到 " + t.name); ce != nil {
			return ce
		}
		t.nextRID++
		rid := t.nextRID
		newCopy := copyVals(vals)
		if ce := f.fireRow(lang.PhaseBeforeRow, lang.EvInsert, rid, nil, newCopy, nil); ce != nil {
			return ce
		}
		t.rows = append(t.rows, &model.Row{RID: rid, Vals: vals})
		f.affected = append(f.affected, rRec{rid: rid, new: copyVals(vals)})
		if ce := f.fireRow(lang.PhaseAfterRow, lang.EvInsert, rid, nil, copyVals(vals), nil); ce != nil {
			return ce
		}
	}
	if ce := f.fireStatement(lang.PhaseAfterStmt, lang.EvInsert); ce != nil {
		return ce
	}
	return nil
}

// ---------- UPDATE ----------

func (f *frame) update(s *lang.UpdateStmt) *model.ChainError {
	t, ce := f.m.db.table(s.Table)
	if ce != nil {
		return ce
	}
	f.t = t
	f.before = copyRowsRef(t.rows)

	var cands []int64
	for _, br := range f.before {
		ok, err := rTruth(s.Where, f.env(br.Vals, t.name))
		if err != nil {
			return f.m.errf("UPDATE WHERE 失败: %v", err)
		}
		if ok {
			cands = append(cands, br.RID)
		}
	}

	if ce := f.fireStatement(lang.PhaseBeforeStmt, lang.EvUpdate); ce != nil {
		return ce
	}
	for _, rid := range cands {
		live := refRowByRID(t, rid)
		if live == nil {
			continue
		}
		oldVals := copyVals(live.Vals)
		f.m.push(model.ChainLink{Kind: "row", Layer: f.depth, Table: t.name, RID: rid, Note: "UPDATE"})

		newVals := copyVals(oldVals)
		assigned := map[string]bool{}
		for _, a := range s.Assigns {
			cn := rNorm(a.Col)
			ct, ok := t.colType(cn)
			if !ok {
				f.m.pop()
				return f.m.errf("UPDATE 列 %s 不存在", a.Col)
			}
			v, err := rEval(a.Expr, f.env(oldVals, t.name))
			if err != nil {
				f.m.pop()
				return f.m.errf("SET %s 求值失败(行 %d): %v", a.Col, rid, err)
			}
			cv, err := model.Coerce(v, ct)
			if err != nil {
				f.m.pop()
				return f.m.errf("%v(行 %d)", err, rid)
			}
			newVals[cn] = cv
			assigned[cn] = true
		}
		changed := refChanged(t, oldVals, newVals, assigned, f.m.db.cfg.SameValueAsChange)

		if ce := f.fireRow(lang.PhaseBeforeRow, lang.EvUpdate, rid, oldVals, newVals, changed); ce != nil {
			f.m.pop()
			return ce
		}
		if ce := f.m.tickWork(fmt.Sprintf("更新 %s 第 %d 行", t.name, rid)); ce != nil {
			f.m.pop()
			return ce
		}
		live.Vals = newVals
		f.affected = append(f.affected, rRec{rid: rid, old: oldVals, new: copyVals(newVals)})
		if ce := f.fireRow(lang.PhaseAfterRow, lang.EvUpdate, rid, oldVals, copyVals(newVals), changed); ce != nil {
			f.m.pop()
			return ce
		}
		f.m.pop()
	}
	if ce := f.fireStatement(lang.PhaseAfterStmt, lang.EvUpdate); ce != nil {
		return ce
	}
	return nil
}

func refRowByRID(t *RTable, rid int64) *model.Row {
	for _, r := range t.rows {
		if r.RID == rid {
			return r
		}
	}
	return nil
}

func refChanged(t *RTable, old, new map[string]any, assigned map[string]bool, sameAs bool) []string {
	var out []string
	for _, c := range t.cols {
		cn := c.Name
		if !assigned[cn] {
			continue
		}
		if sameAs || !model.ValuesEqual(old[cn], new[cn]) {
			out = append(out, cn)
		}
	}
	return out
}

// ---------- DELETE ----------

func (f *frame) delete(s *lang.DeleteStmt) *model.ChainError {
	t, ce := f.m.db.table(s.Table)
	if ce != nil {
		return ce
	}
	f.t = t
	f.before = copyRowsRef(t.rows)

	var cands []int64
	for _, br := range f.before {
		ok, err := rTruth(s.Where, f.env(br.Vals, t.name))
		if err != nil {
			return f.m.errf("DELETE WHERE 失败: %v", err)
		}
		if ok {
			cands = append(cands, br.RID)
		}
	}
	if ce := f.fireStatement(lang.PhaseBeforeStmt, lang.EvDelete); ce != nil {
		return ce
	}
	for _, rid := range cands {
		live := refRowByRID(t, rid)
		if live == nil {
			continue
		}
		oldVals := copyVals(live.Vals)
		f.m.push(model.ChainLink{Kind: "row", Layer: f.depth, Table: t.name, RID: rid, Note: "DELETE"})
		if ce := f.fireRow(lang.PhaseBeforeRow, lang.EvDelete, rid, oldVals, nil, nil); ce != nil {
			f.m.pop()
			return ce
		}
		if ce := f.m.tickWork(fmt.Sprintf("删除 %s 第 %d 行", t.name, rid)); ce != nil {
			f.m.pop()
			return ce
		}
		for i, r := range t.rows {
			if r.RID == rid {
				t.rows = append(t.rows[:i], t.rows[i+1:]...)
				break
			}
		}
		f.affected = append(f.affected, rRec{rid: rid, old: oldVals})
		if ce := f.fireRow(lang.PhaseAfterRow, lang.EvDelete, rid, oldVals, nil, nil); ce != nil {
			f.m.pop()
			return ce
		}
		f.m.pop()
	}
	if ce := f.fireStatement(lang.PhaseAfterStmt, lang.EvDelete); ce != nil {
		return ce
	}
	return nil
}

// ---------- TRUNCATE ----------

func (f *frame) truncate(s *lang.TruncateStmt) *model.ChainError {
	t, ce := f.m.db.table(s.Table)
	if ce != nil {
		return ce
	}
	f.t = t
	f.before = copyRowsRef(t.rows)
	for _, br := range f.before {
		f.affected = append(f.affected, rRec{rid: br.RID, old: copyVals(br.Vals)})
	}
	if ce := f.fireStatement(lang.PhaseBeforeStmt, lang.EvTruncate); ce != nil {
		return ce
	}
	for range t.rows {
		if ce := f.m.tickWork("清空表 " + t.name); ce != nil {
			return ce
		}
	}
	t.rows = nil
	t.nextRID = 0
	if ce := f.fireStatement(lang.PhaseAfterStmt, lang.EvTruncate); ce != nil {
		return ce
	}
	return nil
}

// ---------- SELECT / views ----------

func (m *machine) evalSelect(s *lang.SelectStmt, b *rBinding) ([]string, [][]any, *model.ChainError) {
	cols, src, ce := m.resolve(s.From, b)
	if ce != nil {
		return nil, nil, ce
	}
	e := &rEnv{rowTable: rNorm(s.From)}
	if b != nil {
		e.oldRow = b.oldRow
		e.newRow = b.newRow
	}
	var outCols []string
	for _, item := range s.Items {
		switch {
		case item.Alias == "*" && item.Expr == nil:
			outCols = append(outCols, cols...)
		case item.Alias != "":
			outCols = append(outCols, item.Alias)
		default:
			if ne, ok := item.Expr.(*lang.NameExpr); ok && len(ne.Parts) > 0 {
				outCols = append(outCols, rNorm(ne.Parts[len(ne.Parts)-1]))
			} else {
				outCols = append(outCols, fmt.Sprintf("col%d", len(outCols)+1))
			}
		}
	}
	var projected [][]any
	for _, row := range src {
		e.row = row
		ok, err := rTruth(s.Where, e)
		if err != nil {
			return nil, nil, m.errf("SELECT WHERE 失败: %v", err)
		}
		if !ok {
			continue
		}
		vals := make([]any, 0, len(s.Items))
		for _, item := range s.Items {
			if item.Alias == "*" && item.Expr == nil {
				for _, cn := range cols {
					vals = append(vals, row[cn])
				}
				continue
			}
			v, err := rEval(item.Expr, e)
			if err != nil {
				return nil, nil, m.errf("SELECT 表达式失败: %v", err)
			}
			vals = append(vals, v)
		}
		projected = append(projected, vals)
	}
	return outCols, projected, nil
}

func (m *machine) resolve(name string, b *rBinding) ([]string, []map[string]any, *model.ChainError) {
	n := rNorm(name)
	switch n {
	case "before", "before_table", "old_table":
		if b == nil {
			return nil, nil, m.errf("视图 %s 需触发器上下文", name)
		}
		return b.ownerCols, b.before, nil
	case "current", "current_table", "now_table", "now":
		if b == nil {
			return nil, nil, m.errf("视图 %s 需触发器上下文", name)
		}
		t := m.db.tables[b.table]
		cols := make([]string, 0, len(t.cols))
		rows := make([]map[string]any, 0, len(t.rows))
		for _, c := range t.cols {
			cols = append(cols, c.Name)
		}
		for _, r := range t.rows {
			rows = append(rows, r.Vals)
		}
		return cols, rows, nil
	case "old_rows", "oldrows", "old":
		if b == nil {
			return nil, nil, m.errf("过渡表 %s 需触发器上下文", name)
		}
		return b.ownerCols, b.transOld, nil
	case "new_rows", "newrows", "new":
		if b == nil {
			return nil, nil, m.errf("过渡表 %s 需触发器上下文", name)
		}
		return b.ownerCols, b.transNew, nil
	}
	t, ok := m.db.tables[n]
	if !ok {
		return nil, nil, m.errf("表 %q 不存在", name)
	}
	cols := make([]string, 0, len(t.cols))
	rows := make([]map[string]any, 0, len(t.rows))
	for _, c := range t.cols {
		cols = append(cols, c.Name)
	}
	for _, r := range t.rows {
		rows = append(rows, r.Vals)
	}
	return cols, rows, nil
}

var _ = strings.TrimSpace
