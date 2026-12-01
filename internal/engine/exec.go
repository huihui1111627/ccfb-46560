package engine

import (
	"fmt"
	"sort"
	"strings"

	"triggerdb/internal/lang"
	"triggerdb/internal/model"
)

// run is the mutable execution context of one top-level statement:
// the trace being built and the live causation chain used for errors.
type run struct {
	db    *DB
	trace *Trace
	chain []model.ChainLink
	work  int // work units consumed by this top-level statement
}

func (r *run) push(l model.ChainLink) { r.chain = append(r.chain, l) }

func (r *run) pop() {
	if len(r.chain) > 0 {
		r.chain = r.chain[:len(r.chain)-1]
	}
}

func (r *run) chainCopy() []model.ChainLink {
	return append([]model.ChainLink(nil), r.chain...)
}

// tickWork charges one unit (a trigger evaluation or an applied row mutation)
// and returns a budget error once the per-statement cap is crossed.
func (r *run) tickWork(what string) *model.ChainError {
	r.work++
	if r.work > r.db.cfg.MaxWork {
		r.push(model.ChainLink{Kind: "budget", Note: fmt.Sprintf("执行步数预算 %d 已耗尽（%s）", r.db.cfg.MaxWork, what)})
		return &model.ChainError{
			Message:        fmt.Sprintf("执行步数超过上限 %d，整条语句已回滚（最近动作: %s）", r.db.cfg.MaxWork, what),
			Chain:          r.chainCopy(),
			BudgetExceeded: true,
			Limit:          r.db.cfg.MaxWork,
			WorkUsed:       r.work,
		}
	}
	return nil
}

func (r *run) fail(msg string) *model.ChainError {
	return &model.ChainError{Message: msg, Chain: r.chainCopy()}
}

func (r *run) failf(format string, args ...any) *model.ChainError {
	return r.fail(fmt.Sprintf(format, args...))
}

// Binding is the trigger context passed into a trigger body's statements.
type Binding struct {
	Table     string           // normalized owner target table
	OwnerCols []string         // ordered normalized columns of the owner table
	Before    []map[string]any // owner target snapshot at owner frame start
	OldRow    map[string]any   // row trigger OLD (nil for INSERT)
	NewRow    map[string]any   // row trigger NEW (nil for DELETE)
	TransOld  []map[string]any
	TransNew  []map[string]any
	RID       int64
}

// ChangeRec records one row mutation of a frame for transition tables.
type ChangeRec struct {
	Op  lang.Event
	RID int64
	Old map[string]any
	New map[string]any
}

// Frame is one statement execution (top-level or inside a trigger body).
type Frame struct {
	run      *run
	depth    int
	step     *Step
	text     string
	outer    *Binding
	table    *model.Table
	before   []*model.Row
	affected []ChangeRec
}

// dispatchTop handles the root statement (DDL or DML).
func (r *run) dispatchTop(root *Step, text string, st lang.Stmt) (int, []string, []map[string]any, *model.ChainError) {
	switch s := st.(type) {
	case *lang.CreateTableStmt:
		return 0, nil, nil, r.doCreateTable(root, s)
	case *lang.CreateTriggerStmt:
		return 0, nil, nil, r.doCreateTrigger(root, s)
	case *lang.SelectStmt:
		cols, projected, ce := r.evalSelect(s, nil)
		if ce != nil {
			return 0, nil, nil, ce
		}
		rows := projectedToMaps(cols, projected)
		root.Affected = len(rows)
		return len(rows), cols, rows, nil
	case *lang.SignalStmt:
		return 0, nil, nil, r.failf("SIGNAL: %s", s.Message)
	default:
		f := &Frame{run: r, depth: 1, step: root, text: text}
		if ce := f.execute(st); ce != nil {
			return 0, nil, nil, ce
		}
		return root.Affected, nil, nil, nil
	}
}

// execute runs a DML statement inside this frame.
func (f *Frame) execute(st lang.Stmt) *model.ChainError {
	switch s := st.(type) {
	case *lang.InsertStmt:
		return f.execInsert(s)
	case *lang.UpdateStmt:
		return f.execUpdate(s)
	case *lang.DeleteStmt:
		return f.execDelete(s)
	case *lang.TruncateStmt:
		return f.execTruncate(s)
	case *lang.SignalStmt:
		return f.run.failf("SIGNAL: %s", s.Message)
	case *lang.SelectStmt:
		_, _, ce := f.run.evalSelect(s, f.outer)
		return ce
	default:
		return f.run.failf("触发器体内不支持该语句类型 %T", st)
	}
}

func (f *Frame) rowEnv(row map[string]any, table string) *EvalEnv {
	env := &EvalEnv{Row: row, RowTable: table}
	if f.outer != nil {
		env.Scopes = map[string]map[string]any{}
		if f.outer.OldRow != nil {
			env.Scopes["old"] = f.outer.OldRow
		}
		if f.outer.NewRow != nil {
			env.Scopes["new"] = f.outer.NewRow
		}
	}
	return env
}

func (f *Frame) triggerEnv(oldRow, newRow map[string]any) *EvalEnv {
	row := newRow
	if row == nil {
		row = oldRow
	}
	return &EvalEnv{
		Row:      row,
		RowTable: f.table.Name,
		Scopes:   map[string]map[string]any{"new": newRow, "old": oldRow},
	}
}

func (f *Frame) beforeMaps() []map[string]any {
	out := make([]map[string]any, 0, len(f.before))
	for _, r := range f.before {
		out = append(out, copyMap(r.Vals))
	}
	return out
}

func (f *Frame) ownerCols() []string {
	out := make([]string, 0, len(f.table.Columns))
	for _, c := range f.table.Columns {
		out = append(out, c.Name)
	}
	return out
}

func (f *Frame) statementBinding() *Binding {
	b := &Binding{Table: f.table.Name, OwnerCols: f.ownerCols(), Before: f.beforeMaps()}
	for _, rec := range f.affected {
		if rec.Old != nil {
			b.TransOld = append(b.TransOld, rec.Old)
		}
		if rec.New != nil {
			b.TransNew = append(b.TransNew, rec.New)
		}
	}
	return b
}

// ---------- trigger selection & firing ----------

func (f *Frame) triggersFor(phase lang.Phase, ev lang.Event) []*Trigger {
	var list []*Trigger
	for _, tr := range f.run.db.triggers {
		d := tr.Def
		if norm(d.Table) == f.table.Name && d.Phase == phase && d.Event == ev {
			list = append(list, tr)
		}
	}
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].Def.Order != list[j].Def.Order {
			return list[i].Def.Order < list[j].Def.Order
		}
		return list[i].ID < list[j].ID
	})
	return list
}

func phaseLabel(p lang.Phase) string {
	switch p {
	case lang.PhaseBeforeStmt:
		return "语句前"
	case lang.PhaseBeforeRow:
		return "行改前"
	case lang.PhaseAfterRow:
		return "行改后"
	case lang.PhaseAfterStmt:
		return "语句后"
	}
	return string(p)
}

func (f *Frame) fireStatement(phase lang.Phase, ev lang.Event) *model.ChainError {
	for _, tr := range f.triggersFor(phase, ev) {
		if ce := f.run.tickWork("语句级触发器评估 " + tr.Def.Name); ce != nil {
			return ce
		}
		def := tr.Def
		ts := f.run.trace.add(&Step{
			Kind: StepTrigger, ParentSeq: f.step.Seq, Level: f.step.Level + 1,
			Layer: f.depth, Trigger: def.Name, Phase: string(phase), Event: string(ev),
			Order: def.Order, Table: f.table.Name, Columns: append([]string(nil), def.Columns...),
			When: def.WhenText, Fired: true, Status: "ok",
			Title: fmt.Sprintf("触发器 %s · %s %s · ORDER=%d", def.Name, phaseLabel(phase), ev, def.Order),
		})
		bind := f.statementBinding()
		if ce := f.run.fireTriggerBody(tr, bind, ts, f.depth); ce != nil {
			ts.Status = "error"
			return ce
		}
	}
	return nil
}

func (f *Frame) fireRow(phase lang.Phase, ev lang.Event, rid int64, oldRow, newRow map[string]any, changedCols []string) *model.ChainError {
	for _, tr := range f.triggersFor(phase, ev) {
		if ce := f.run.tickWork(fmt.Sprintf("行级触发器评估 %s（第 %d 行）", tr.Def.Name, rid)); ce != nil {
			return ce
		}
		def := tr.Def
		// OF column filter
		if len(def.Columns) > 0 {
			hit := false
			for _, c := range def.Columns {
				for _, cc := range changedCols {
					if norm(c) == cc {
						hit = true
					}
				}
			}
			if !hit {
				f.run.trace.add(&Step{
					Kind: StepSkip, ParentSeq: f.step.Seq, Level: f.step.Level + 1, Layer: f.depth,
					Trigger: def.Name, Phase: string(phase), Event: string(ev), Order: def.Order,
					Table: f.table.Name, RID: rid, Columns: append([]string(nil), def.Columns...),
					SkipReason: fmt.Sprintf("OF 列 %s 均未发生有效变更（本次变更列: %s）", strings.Join(def.Columns, ","), strings.Join(changedCols, ",")),
					Status:     "skipped",
					Title:      fmt.Sprintf("触发器 %s 跳过：监听列未变化", def.Name),
				})
				continue
			}
		}
		// WHEN filter
		if def.When != nil {
			ok, err := evalBool(def.When, f.triggerEnv(oldRow, newRow))
			if err != nil {
				return f.run.failf("触发器 %s 的 WHEN 求值失败（表 %s 第 %d 行）: %v", def.Name, f.table.Name, rid, err)
			}
			if !ok {
				f.run.trace.add(&Step{
					Kind: StepSkip, ParentSeq: f.step.Seq, Level: f.step.Level + 1, Layer: f.depth,
					Trigger: def.Name, Phase: string(phase), Event: string(ev), Order: def.Order,
					Table: f.table.Name, RID: rid, When: def.WhenText, SkipReason: "WHEN 条件结果为假",
					Status: "skipped", Title: fmt.Sprintf("触发器 %s 跳过：WHEN 不满足", def.Name),
				})
				continue
			}
		}
		ts := f.run.trace.add(&Step{
			Kind: StepTrigger, ParentSeq: f.step.Seq, Level: f.step.Level + 1,
			Layer: f.depth, Trigger: def.Name, Phase: string(phase), Event: string(ev),
			Order: def.Order, Table: f.table.Name, RID: rid,
			Columns: append([]string(nil), def.Columns...), When: def.WhenText,
			Fired: true, Status: "ok",
			Title: fmt.Sprintf("触发器 %s · %s %s · 第 %d 行 · ORDER=%d", def.Name, phaseLabel(phase), ev, rid, def.Order),
		})
		bind := &Binding{
			Table: f.table.Name, OwnerCols: f.ownerCols(), Before: f.beforeMaps(),
			OldRow: oldRow, NewRow: newRow, RID: rid,
		}
		if oldRow != nil {
			bind.TransOld = []map[string]any{oldRow}
		}
		if newRow != nil {
			bind.TransNew = []map[string]any{newRow}
		}
		if ce := f.run.fireTriggerBody(tr, bind, ts, f.depth); ce != nil {
			ts.Status = "error"
			return ce
		}
	}
	return nil
}

// fireTriggerBody executes every statement of a trigger body as child frames.
func (r *run) fireTriggerBody(tr *Trigger, bind *Binding, ts *Step, parentDepth int) *model.ChainError {
	def := tr.Def
	r.push(model.ChainLink{
		Kind: "trigger", Layer: parentDepth, Trigger: def.Name,
		Phase: string(def.Phase), Event: string(def.Event), Table: def.Table,
		Order: def.Order, RID: bind.RID, Row: bind.OldRow,
	})
	for i, bs := range def.Body {
		depth := parentDepth + 1
		if depth > r.db.cfg.MaxDepth {
			link := model.ChainLink{
				Kind: "depth", Layer: depth,
				Note: fmt.Sprintf("触发器 %s 体内第 %d/%d 条语句试图进入第 %d 层，超过上限 %d",
					def.Name, i+1, len(def.Body), depth, r.db.cfg.MaxDepth),
			}
			r.push(link)
			ce := &model.ChainError{
				Message:       fmt.Sprintf("嵌套深度超过上限 %d：在第 %d 层（触发器 %s）溢出", r.db.cfg.MaxDepth, depth, def.Name),
				Chain:         r.chainCopy(),
				DepthExceeded: true,
				Limit:         r.db.cfg.MaxDepth,
				AtLayer:       depth,
			}
			return ce
		}
		text := bs.Text
		cstep := r.trace.add(&Step{
			Kind: StepStatement, ParentSeq: ts.Seq, Level: ts.Level + 1, Layer: depth,
			SQL: text, Source: "trigger", Op: opName(bs.Stmt), Table: tableNameOf(bs.Stmt),
			Title: fmt.Sprintf("触发器 %s 体 · 第 %d 条语句（第 %d 层）", def.Name, i+1, depth),
		})
		r.push(model.ChainLink{Kind: "trigger-stmt", Layer: depth, Statement: text})
		cf := &Frame{run: r, depth: depth, step: cstep, text: text, outer: bind}
		ce := cf.execute(bs.Stmt)
		r.pop() // trigger-stmt link
		if ce != nil {
			cstep.Status = "error"
			return ce
		}
		cstep.Status = "ok"
	}
	r.pop() // trigger link
	return nil
}

// ---------- INSERT ----------

type insertPlan struct {
	vals []any // raw evaluated values, aligned with target columns
}

func (f *Frame) execInsert(s *lang.InsertStmt) *model.ChainError {
	t, ce := f.run.mustTable(s.Table)
	if ce != nil {
		return ce
	}
	f.table = t
	f.before = copyRows(t.Rows)

	tcols, ce := f.targetColumns(t, s.Columns)
	if ce != nil {
		return ce
	}
	var plans []insertPlan
	if s.Select != nil {
		_, projected, ce := f.run.evalSelect(s.Select, f.outer)
		if ce != nil {
			return ce
		}
		if len(projected) > 0 && len(projected[0]) != len(tcols) {
			return f.run.failf("INSERT...SELECT 列数不匹配：目标 %d 列，SELECT %d 列", len(tcols), len(projected[0]))
		}
		for _, row := range projected {
			plans = append(plans, insertPlan{vals: row})
		}
	} else {
		if len(s.Values) != len(tcols) {
			return f.run.failf("INSERT 值数量 %d 与列数量 %d 不一致", len(s.Values), len(tcols))
		}
		vals := make([]any, 0, len(s.Values))
		for _, e := range s.Values {
			v, err := evalExpr(e, f.rowEnv(nil, t.Name))
			if err != nil {
				return f.run.failf("INSERT 值求值失败: %v", err)
			}
			vals = append(vals, v)
		}
		plans = append(plans, insertPlan{vals: vals})
	}

	if ce := f.fireStatement(lang.PhaseBeforeStmt, lang.EvInsert); ce != nil {
		return ce
	}
	for _, plan := range plans {
		rowVals := map[string]any{}
		for i, cn := range tcols {
			ct, _ := colTypeOf(t, cn)
			cv, err := model.Coerce(plan.vals[i], ct)
			if err != nil {
				return f.run.failf("INSERT 列 %s: %v", cn, err)
			}
			rowVals[cn] = cv
		}
		if ce := f.run.tickWork("插入一行到 " + t.Name); ce != nil {
			return ce
		}
		t.NextRID++
		rid := t.NextRID
		newRow := &model.Row{RID: rid, Vals: rowVals}
		newCopy := copyMap(rowVals)

		if ce := f.fireRow(lang.PhaseBeforeRow, lang.EvInsert, rid, nil, newCopy, nil); ce != nil {
			return ce
		}
		t.Rows = append(t.Rows, newRow)
		f.affected = append(f.affected, ChangeRec{Op: lang.EvInsert, RID: rid, New: copyMap(rowVals)})
		f.run.trace.add(&Step{
			Kind: StepChange, ParentSeq: f.step.Seq, Level: f.step.Level + 1, Layer: f.depth,
			Table: t.Name, Op: "INSERT", RID: rid, New: copyMap(rowVals),
			Title: fmt.Sprintf("插入 %s 第 %d 行", t.Name, rid),
		})
		if ce := f.fireRow(lang.PhaseAfterRow, lang.EvInsert, rid, nil, copyMap(rowVals), nil); ce != nil {
			return ce
		}
	}
	if ce := f.fireStatement(lang.PhaseAfterStmt, lang.EvInsert); ce != nil {
		return ce
	}
	f.step.Affected = len(f.affected)
	return nil
}

func (f *Frame) targetColumns(t *model.Table, explicit []string) ([]string, *model.ChainError) {
	if len(explicit) == 0 {
		out := make([]string, 0, len(t.Columns))
		for _, c := range t.Columns {
			out = append(out, c.Name)
		}
		return out, nil
	}
	out := make([]string, 0, len(explicit))
	seen := map[string]bool{}
	for _, c := range explicit {
		cn := norm(c)
		if _, ok := colTypeOf(t, cn); !ok {
			return nil, f.run.failf("列 %q 不存在于表 %s", c, t.Name)
		}
		if seen[cn] {
			return nil, f.run.failf("INSERT 列 %s 重复", c)
		}
		seen[cn] = true
		out = append(out, cn)
	}
	return out, nil
}

// ---------- UPDATE ----------

func (f *Frame) execUpdate(s *lang.UpdateStmt) *model.ChainError {
	t, ce := f.run.mustTable(s.Table)
	if ce != nil {
		return ce
	}
	f.table = t
	f.before = copyRows(t.Rows)

	// Stable candidate set from the start snapshot, evaluated on BEFORE image.
	var cands []int64
	for _, br := range f.before {
		ok, err := evalBool(s.Where, f.rowEnv(br.Vals, t.Name))
		if err != nil {
			return f.run.failf("UPDATE WHERE 求值失败: %v", err)
		}
		if ok {
			cands = append(cands, br.RID)
		}
	}

	if ce := f.fireStatement(lang.PhaseBeforeStmt, lang.EvUpdate); ce != nil {
		return ce
	}
	for _, rid := range cands {
		live := rowByRID(t, rid)
		if live == nil {
			f.run.trace.add(&Step{
				Kind: StepNote, ParentSeq: f.step.Seq, Level: f.step.Level + 1, Layer: f.depth,
				Table: t.Name, RID: rid, Status: "skipped",
				Title: fmt.Sprintf("候选行第 %d 行已被连锁操作删除，本行跳过", rid),
			})
			continue
		}
		oldVals := copyMap(live.Vals)
		f.run.push(model.ChainLink{Kind: "row", Layer: f.depth, Table: t.Name, RID: rid, Note: "UPDATE"})

		newVals := copyMap(oldVals)
		assigned := map[string]bool{}
		for _, a := range s.Assigns {
			cn := norm(a.Col)
			ct, ok := colTypeOf(t, cn)
			if !ok {
				f.run.pop()
				return f.run.failf("UPDATE 目标列 %q 不存在于表 %s", a.Col, t.Name)
			}
			v, err := evalExpr(a.Expr, f.rowEnv(oldVals, t.Name))
			if err != nil {
				f.run.pop()
				return f.run.failf("UPDATE SET %s 求值失败（%s 第 %d 行）: %v", a.Col, t.Name, rid, err)
			}
			cv, err := model.Coerce(v, ct)
			if err != nil {
				f.run.pop()
				return f.run.failf("%v（%s 第 %d 行）", err, t.Name, rid)
			}
			newVals[cn] = cv
			assigned[cn] = true
		}
		changedCols := changedColumns(t, oldVals, newVals, assigned, f.run.db.cfg.SameValueAsChange)

		if ce := f.fireRow(lang.PhaseBeforeRow, lang.EvUpdate, rid, oldVals, newVals, changedCols); ce != nil {
			f.run.pop()
			return ce
		}
		if ce := f.run.tickWork(fmt.Sprintf("更新 %s 第 %d 行", t.Name, rid)); ce != nil {
			f.run.pop()
			return ce
		}
		live.Vals = newVals
		f.affected = append(f.affected, ChangeRec{Op: lang.EvUpdate, RID: rid, Old: oldVals, New: copyMap(newVals)})
		f.run.trace.add(&Step{
			Kind: StepChange, ParentSeq: f.step.Seq, Level: f.step.Level + 1, Layer: f.depth,
			Table: t.Name, Op: "UPDATE", RID: rid, Old: oldVals, New: copyMap(newVals),
			Title: fmt.Sprintf("更新 %s 第 %d 行（变更列: %s）", t.Name, rid, strings.Join(changedCols, ",")),
		})
		if ce := f.fireRow(lang.PhaseAfterRow, lang.EvUpdate, rid, oldVals, copyMap(newVals), changedCols); ce != nil {
			f.run.pop()
			return ce
		}
		f.run.pop() // row link
	}
	if ce := f.fireStatement(lang.PhaseAfterStmt, lang.EvUpdate); ce != nil {
		return ce
	}
	f.step.Affected = len(f.affected)
	return nil
}

func changedColumns(t *model.Table, old, new map[string]any, assigned map[string]bool, sameAsChange bool) []string {
	var out []string
	for _, c := range t.Columns {
		cn := c.Name
		if !assigned[cn] {
			continue
		}
		if sameAsChange {
			out = append(out, cn)
			continue
		}
		if !model.ValuesEqual(old[cn], new[cn]) {
			out = append(out, cn)
		}
	}
	return out
}

// ---------- DELETE ----------

func (f *Frame) execDelete(s *lang.DeleteStmt) *model.ChainError {
	t, ce := f.run.mustTable(s.Table)
	if ce != nil {
		return ce
	}
	f.table = t
	f.before = copyRows(t.Rows)

	var cands []int64
	for _, br := range f.before {
		ok, err := evalBool(s.Where, f.rowEnv(br.Vals, t.Name))
		if err != nil {
			return f.run.failf("DELETE WHERE 求值失败: %v", err)
		}
		if ok {
			cands = append(cands, br.RID)
		}
	}

	if ce := f.fireStatement(lang.PhaseBeforeStmt, lang.EvDelete); ce != nil {
		return ce
	}
	for _, rid := range cands {
		live := rowByRID(t, rid)
		if live == nil {
			f.run.trace.add(&Step{
				Kind: StepNote, ParentSeq: f.step.Seq, Level: f.step.Level + 1, Layer: f.depth,
				Table: t.Name, RID: rid, Status: "skipped",
				Title: fmt.Sprintf("候选行第 %d 行已被连锁操作删除，本行跳过", rid),
			})
			continue
		}
		oldVals := copyMap(live.Vals)
		f.run.push(model.ChainLink{Kind: "row", Layer: f.depth, Table: t.Name, RID: rid, Note: "DELETE"})

		if ce := f.fireRow(lang.PhaseBeforeRow, lang.EvDelete, rid, oldVals, nil, nil); ce != nil {
			f.run.pop()
			return ce
		}
		if ce := f.run.tickWork(fmt.Sprintf("删除 %s 第 %d 行", t.Name, rid)); ce != nil {
			f.run.pop()
			return ce
		}
		for i, r := range t.Rows {
			if r.RID == rid {
				t.Rows = append(t.Rows[:i], t.Rows[i+1:]...)
				break
			}
		}
		f.affected = append(f.affected, ChangeRec{Op: lang.EvDelete, RID: rid, Old: oldVals})
		f.run.trace.add(&Step{
			Kind: StepChange, ParentSeq: f.step.Seq, Level: f.step.Level + 1, Layer: f.depth,
			Table: t.Name, Op: "DELETE", RID: rid, Old: oldVals,
			Title: fmt.Sprintf("删除 %s 第 %d 行", t.Name, rid),
		})
		if ce := f.fireRow(lang.PhaseAfterRow, lang.EvDelete, rid, oldVals, nil, nil); ce != nil {
			f.run.pop()
			return ce
		}
		f.run.pop()
	}
	if ce := f.fireStatement(lang.PhaseAfterStmt, lang.EvDelete); ce != nil {
		return ce
	}
	f.step.Affected = len(f.affected)
	return nil
}

// ---------- TRUNCATE ----------

func (f *Frame) execTruncate(s *lang.TruncateStmt) *model.ChainError {
	t, ce := f.run.mustTable(s.Table)
	if ce != nil {
		return ce
	}
	f.table = t
	f.before = copyRows(t.Rows)
	// The whole table is the OLD transition set for truncate triggers.
	for _, br := range f.before {
		f.affected = append(f.affected, ChangeRec{Op: lang.EvTruncate, RID: br.RID, Old: copyMap(br.Vals)})
	}

	if ce := f.fireStatement(lang.PhaseBeforeStmt, lang.EvTruncate); ce != nil {
		return ce
	}

	for range t.Rows {
		if ce := f.run.tickWork("清空表 " + t.Name); ce != nil {
			return ce
		}
	}
	removed := make([]map[string]any, 0, len(t.Rows))
	for _, r := range t.Rows {
		removed = append(removed, copyMap(r.Vals))
	}
	t.Rows = nil
	t.NextRID = 0
	f.step.Affected = len(removed)
	f.run.trace.add(&Step{
		Kind: StepTruncate, ParentSeq: f.step.Seq, Level: f.step.Level + 1, Layer: f.depth,
		Table: t.Name, Op: "TRUNCATE", Removed: removed,
		Title: fmt.Sprintf("清空表 %s（移除 %d 行，不触发任何行级触发器）", t.Name, len(removed)),
	})

	if ce := f.fireStatement(lang.PhaseAfterStmt, lang.EvTruncate); ce != nil {
		return ce
	}
	return nil
}

// ---------- SELECT / virtual relations ----------

// evalSelect evaluates a SELECT against a real table or a trigger virtual view.
// Returns output column names and projected rows (raw values, item order).
func (r *run) evalSelect(s *lang.SelectStmt, outer *Binding) ([]string, [][]any, *model.ChainError) {
	cols, srcRows, ce := r.resolveRelation(s.From, outer)
	if ce != nil {
		return nil, nil, ce
	}
	env := &EvalEnv{RowTable: norm(s.From), Scopes: scopeFromBinding(outer)}
	outCols := make([]string, 0, len(s.Items))
	var outRows [][]any
	for _, src := range srcRows {
		env.Row = src
		ok, err := evalBool(s.Where, env)
		if err != nil {
			return nil, nil, r.failf("SELECT WHERE 求值失败: %v", err)
		}
		if !ok {
			continue
		}
		vals := make([]any, 0, len(s.Items))
		for _, item := range s.Items {
			if item.Alias == "*" && item.Expr == nil {
				for _, cn := range cols {
					vals = append(vals, src[cn])
				}
				continue
			}
			v, err := evalExpr(item.Expr, env)
			if err != nil {
				return nil, nil, r.failf("SELECT 表达式求值失败: %v", err)
			}
			vals = append(vals, v)
		}
		outRows = append(outRows, vals)
	}
	// derive output column names
	for _, item := range s.Items {
		if item.Alias != "" && item.Alias != "*" {
			outCols = append(outCols, item.Alias)
		} else if item.Alias == "*" && item.Expr == nil {
			outCols = append(outCols, cols...)
		} else if ne, ok := item.Expr.(*lang.NameExpr); ok && len(ne.Parts) > 0 {
			outCols = append(outCols, norm(ne.Parts[len(ne.Parts)-1]))
		} else {
			outCols = append(outCols, fmt.Sprintf("col%d", len(outCols)+1))
		}
	}
	return outCols, outRows, nil
}

func scopeFromBinding(b *Binding) map[string]map[string]any {
	if b == nil {
		return nil
	}
	m := map[string]map[string]any{}
	if b.OldRow != nil {
		m["old"] = b.OldRow
	}
	if b.NewRow != nil {
		m["new"] = b.NewRow
	}
	return m
}

// resolveRelation returns ordered column names and live row maps for a FROM
// source. Special names expose the separated before/current/transition views.
func (r *run) resolveRelation(name string, outer *Binding) ([]string, []map[string]any, *model.ChainError) {
	n := norm(name)
	// virtual views (only meaningful inside a trigger binding)
	switch n {
	case "before", "before_table", "old_table":
		if outer == nil {
			return nil, nil, r.failf("视图 %q 只能在触发器上下文中使用", name)
		}
		return outer.OwnerCols, outer.Before, nil
	case "current", "current_table", "now_table", "now":
		if outer == nil {
			return nil, nil, r.failf("视图 %q 只能在触发器上下文中使用", name)
		}
		t := r.db.tables[outer.Table]
		if t == nil {
			return nil, nil, r.failf("内部错误：视图 CURRENT 的目标表 %s 不存在", outer.Table)
		}
		cols := make([]string, 0, len(t.Columns))
		rows := make([]map[string]any, 0, len(t.Rows))
		for _, c := range t.Columns {
			cols = append(cols, c.Name)
		}
		for _, row := range t.Rows {
			rows = append(rows, row.Vals)
		}
		return cols, rows, nil
	case "old_rows", "oldrows", "old":
		if outer == nil {
			return nil, nil, r.failf("过渡表 %q 只能在触发器上下文中使用", name)
		}
		return outer.OwnerCols, outer.TransOld, nil
	case "new_rows", "newrows", "new":
		if outer == nil {
			return nil, nil, r.failf("过渡表 %q 只能在触发器上下文中使用", name)
		}
		return outer.OwnerCols, outer.TransNew, nil
	}
	t := r.db.tables[n]
	if t == nil {
		return nil, nil, r.failf("表 %q 不存在", name)
	}
	cols := make([]string, 0, len(t.Columns))
	rows := make([]map[string]any, 0, len(t.Rows))
	for _, c := range t.Columns {
		cols = append(cols, c.Name)
	}
	for _, row := range t.Rows {
		rows = append(rows, row.Vals)
	}
	return cols, rows, nil
}

func (r *run) mustTable(name string) (*model.Table, *model.ChainError) {
	t := r.db.tables[norm(name)]
	if t == nil {
		return nil, r.failf("表 %q 不存在", name)
	}
	return t, nil
}

// ---------- DDL ----------

func (r *run) doCreateTable(root *Step, s *lang.CreateTableStmt) *model.ChainError {
	name := norm(s.Name)
	if _, exists := r.db.tables[name]; exists {
		return r.failf("表 %q 已存在", s.Name)
	}
	if len(s.Cols) == 0 {
		return r.failf("建表 %s 至少需要一列", s.Name)
	}
	t := &model.Table{Name: name}
	seen := map[string]bool{}
	for _, cd := range s.Cols {
		cn := norm(cd.Name)
		if cn == "" {
			return r.failf("存在空列名")
		}
		if seen[cn] {
			return r.failf("表 %s 中列 %s 重复", s.Name, cd.Name)
		}
		seen[cn] = true
		t.Columns = append(t.Columns, model.Column{Name: cn, Type: model.NormalizeType(cd.Type)})
	}
	r.db.tables[name] = t
	r.db.tableOrder = append(r.db.tableOrder, name)
	root.Detail = fmt.Sprintf("创建表 %s（%d 列）", name, len(t.Columns))
	return nil
}

func (r *run) doCreateTrigger(root *Step, s *lang.CreateTriggerStmt) *model.ChainError {
	name := norm(s.Name)
	for _, tr := range r.db.triggers {
		if norm(tr.Def.Name) == name {
			return r.failf("触发器 %q 已存在", s.Name)
		}
	}
	t, ok := r.db.tables[norm(s.Table)]
	if !ok {
		return r.failf("触发器挂载的表 %q 不存在", s.Table)
	}
	if s.Phase.RowLevel() && s.Event == lang.EvTruncate {
		return r.failf("TRUNCATE 事件只有语句级时机（BEFORE/AFTER STATEMENT），没有行级触发器")
	}
	if len(s.Columns) > 0 && s.Event != lang.EvUpdate {
		return r.failf("OF 列过滤只能用于 UPDATE 事件触发器")
	}
	if len(s.Columns) > 0 && !s.Phase.RowLevel() {
		return r.failf("OF 列过滤只能用于行级（BEFORE/AFTER ROW）触发器")
	}
	for _, c := range s.Columns {
		if _, ok := colTypeOf(t, c); !ok {
			return r.failf("触发器 OF 列 %q 不存在于表 %s", c, s.Table)
		}
	}
	if s.When != nil && !s.Phase.RowLevel() {
		return r.failf("WHEN 条件只能用于行级（BEFORE/AFTER ROW）触发器")
	}
	for i, bs := range s.Body {
		if ce := validateBodyStmt(r, t, bs.Stmt); ce != nil {
			return r.failf("触发器体第 %d 条语句非法: %v", i+1, ce.Message)
		}
	}
	r.db.trigSeq++
	r.db.triggers = append(r.db.triggers, &Trigger{ID: r.db.trigSeq, Def: s})
	root.Detail = fmt.Sprintf("创建触发器 %s（%s %s ON %s，ORDER=%d，体 %d 条）",
		s.Name, s.Phase, s.Event, s.Table, s.Order, len(s.Body))
	return nil
}

// validateBodyStmt performs static checks on a trigger body statement.
func validateBodyStmt(r *run, owner *model.Table, st lang.Stmt) *model.ChainError {
	switch s := st.(type) {
	case *lang.InsertStmt:
		t, ce := r.mustTable(s.Table)
		if ce != nil {
			return ce
		}
		cols := s.Columns
		if len(cols) == 0 {
			cols = make([]string, len(t.Columns))
			for i, c := range t.Columns {
				cols[i] = c.Name
			}
		}
		for _, c := range cols {
			if _, ok := colTypeOf(t, c); !ok {
				return r.failf("INSERT 列 %q 不存在于表 %s", c, t.Name)
			}
		}
		if s.Select != nil {
			_, _, ce := r.resolveRelation(s.Select.From, nil)
			// virtual views are allowed at runtime only with a binding; a body
			// statement always runs with the trigger binding, so skip the
			// nil-binding check here by validating the real table case only.
			if ce != nil && !isVirtualName(s.Select.From) {
				return ce
			}
			if len(s.Select.Items) != len(cols) {
				return r.failf("INSERT...SELECT 列数 %d 与目标列数 %d 不一致", len(s.Select.Items), len(cols))
			}
		} else if len(s.Values) != len(cols) {
			return r.failf("INSERT 值数 %d 与列数 %d 不一致", len(s.Values), len(cols))
		}
	case *lang.UpdateStmt:
		t, ce := r.mustTable(s.Table)
		if ce != nil {
			return ce
		}
		for _, a := range s.Assigns {
			if _, ok := colTypeOf(t, a.Col); !ok {
				return r.failf("UPDATE 列 %q 不存在于表 %s", a.Col, t.Name)
			}
		}
	case *lang.DeleteStmt:
		if _, ce := r.mustTable(s.Table); ce != nil {
			return ce
		}
	case *lang.TruncateStmt:
		if _, ce := r.mustTable(s.Table); ce != nil {
			return ce
		}
	case *lang.SignalStmt:
		// always valid
	default:
		return r.failf("触发器体内只允许 INSERT/UPDATE/DELETE/TRUNCATE/SIGNAL（INSERT...SELECT 可用）")
	}
	return nil
}

func isVirtualName(name string) bool {
	switch norm(name) {
	case "before", "before_table", "old_table", "current", "current_table", "now_table", "now",
		"old_rows", "oldrows", "old", "new_rows", "newrows", "new":
		return true
	}
	return false
}

// ---------- statement metadata helpers ----------

func opName(st lang.Stmt) string {
	switch st.(type) {
	case *lang.CreateTableStmt:
		return "CREATE TABLE"
	case *lang.CreateTriggerStmt:
		return "CREATE TRIGGER"
	case *lang.InsertStmt:
		return "INSERT"
	case *lang.UpdateStmt:
		return "UPDATE"
	case *lang.DeleteStmt:
		return "DELETE"
	case *lang.TruncateStmt:
		return "TRUNCATE"
	case *lang.SelectStmt:
		return "SELECT"
	case *lang.SignalStmt:
		return "SIGNAL"
	}
	return "?"
}

func tableNameOf(st lang.Stmt) string {
	switch s := st.(type) {
	case *lang.CreateTableStmt:
		return s.Name
	case *lang.CreateTriggerStmt:
		return s.Table
	case *lang.InsertStmt:
		return s.Table
	case *lang.UpdateStmt:
		return s.Table
	case *lang.DeleteStmt:
		return s.Table
	case *lang.TruncateStmt:
		return s.Table
	case *lang.SelectStmt:
		return s.From
	case *lang.SignalStmt:
		return ""
	}
	return ""
}

// projectedToMaps turns projected value rows into column-name maps for the
// SELECT API response.
func projectedToMaps(cols []string, projected [][]any) []map[string]any {
	out := make([]map[string]any, 0, len(projected))
	for _, vals := range projected {
		m := map[string]any{}
		for i, cn := range cols {
			if i < len(vals) {
				m[cn] = vals[i]
			}
		}
		out = append(out, m)
	}
	return out
}

func rootTitle(st lang.Stmt) string {
	switch s := st.(type) {
	case *lang.CreateTableStmt:
		return fmt.Sprintf("建表 %s", s.Name)
	case *lang.CreateTriggerStmt:
		return fmt.Sprintf("创建触发器 %s", s.Name)
	case *lang.InsertStmt:
		return fmt.Sprintf("插入 %s", s.Table)
	case *lang.UpdateStmt:
		return fmt.Sprintf("更新 %s", s.Table)
	case *lang.DeleteStmt:
		return fmt.Sprintf("删除 %s", s.Table)
	case *lang.TruncateStmt:
		return fmt.Sprintf("清空 %s", s.Table)
	case *lang.SelectStmt:
		return fmt.Sprintf("查询 %s", s.From)
	case *lang.SignalStmt:
		return "SIGNAL"
	}
	return "语句"
}
