package difftest

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"triggerdb/internal/demo"
	"triggerdb/internal/engine"
	"triggerdb/internal/lang"
	"triggerdb/internal/model"
	"triggerdb/internal/ref"
)

type Mismatch struct {
	Setup        int
	Phase        string
	StatementIdx int
	SQL          string
	EngineOK     bool
	RefOK        bool
	EngineDepth  bool
	RefDepth     bool
	EngineBudget bool
	RefBudget    bool
	StateDiff    string
	EngineErr    string
	RefErr       string
}

type Report struct {
	Opts            Options
	Elapsed         time.Duration
	SetupsRun       int
	StatementsRun   int
	Comparisons     int
	Committed       int
	RolledBack      int
	DepthRollbacks  int
	BudgetRollbacks int
	SetupFailures   []string
	Mismatch        *Mismatch
	DemoMismatch    *Mismatch
}

// Run executes the full fixed-seed differential campaign.
func Run(opts Options) *Report {
	start := time.Now()
	rep := &Report{Opts: opts}
	master := newRand(opts.MasterSeed)

	for i := 0; i < opts.Setups; i++ {
		setup := GenSetup(i, master, opts.Workload)
		rep.SetupsRun++
		e := engine.New(setup.Cfg)
		rf := ref.New(setup.Cfg)

		// ---- setup phase: DDL + seed inserts + trigger definitions ----
		setupStmts := make([]string, 0, len(setup.DDL)+len(setup.SeedSQL)+len(setup.TrigSQL))
		setupPhase := make([]string, 0)
		for _, sql := range setup.DDL {
			setupStmts = append(setupStmts, sql)
			setupPhase = append(setupPhase, "create-table")
		}
		for _, sql := range setup.SeedSQL {
			setupStmts = append(setupStmts, sql)
			setupPhase = append(setupPhase, "seed-insert")
		}
		for _, sql := range setup.TrigSQL {
			setupStmts = append(setupStmts, sql)
			setupPhase = append(setupPhase, "create-trigger")
		}
		for si, sql := range setupStmts {
			rep.StatementsRun++
			re := e.ExecuteOne(sql)
			ro := rf.ExecOne(sql)
			rep.Comparisons++
			if !re.OK || !ro.OK {
				rep.SetupFailures = append(rep.SetupFailures, fmt.Sprintf(
					"setup %d [%s] stmt#%d failed: engineOK=%v refOK=%v\nSQL: %s\nengineErr: %s\nrefErr: %s",
					i, setupPhase[si], si, re.OK, ro.OK, sql, errTextE(re), errTextR(ro)))
				rep.Mismatch = &Mismatch{
					Setup: i, Phase: "setup:" + setupPhase[si], StatementIdx: si, SQL: sql,
					EngineOK: re.OK, RefOK: ro.OK,
					EngineErr: errTextE(re), RefErr: errTextR(ro),
					StateDiff: diffState(e, rf),
				}
				rep.Elapsed = time.Since(start)
				return rep
			}
			if m := compareStates(i, "setup:"+setupPhase[si], si, sql, re, ro, e, rf); m != nil {
				rep.Mismatch = m
				rep.Elapsed = time.Since(start)
				return rep
			}
		}

		// ---- workload phase ----
		for wi, sql := range setup.Workload {
			rep.StatementsRun++
			re := e.ExecuteOne(sql)
			ro := rf.ExecOne(sql)
			rep.Comparisons++
			if re.OK {
				rep.Committed++
			} else {
				rep.RolledBack++
				if re.Error != nil && re.Error.DepthExceeded {
					rep.DepthRollbacks++
				}
				if re.Error != nil && re.Error.BudgetExceeded {
					rep.BudgetRollbacks++
				}
			}
			if m := compareStates(i, "workload", wi, sql, re, ro, e, rf); m != nil {
				rep.Mismatch = m
				rep.Elapsed = time.Since(start)
				return rep
			}
		}
		if (i+1)%25 == 0 {
			fmt.Printf("  ... %d/%d 套, 已比对 %d 条语句 (回滚 %d, 深度溢出 %d, 步数预算 %d)\n",
				i+1, opts.Setups, rep.Comparisons, rep.RolledBack, rep.DepthRollbacks, rep.BudgetRollbacks)
		}
	}

	// ---- hand-written Chinese domain demo through both implementations ----
	rep.DemoMismatch = RunDemoComparison()
	rep.Elapsed = time.Since(start)
	return rep
}

// RunDemoComparison runs the embedded 虫草收购站 demo script through both
// engines, statement by statement, comparing state and outcome.
func RunDemoComparison() *Mismatch {
	parsed, err := lang.ParseScript(demo.SQL())
	if err != nil {
		return &Mismatch{Phase: "demo-parse", SQL: demo.SQL(), EngineErr: err.Error()}
	}
	e := engine.New(model.DefaultConfig())
	rf := ref.New(model.DefaultConfig())
	for i, ps := range parsed {
		re := e.ExecuteOne(ps.Text)
		ro := rf.ExecOne(ps.Text)
		if !re.OK || !ro.OK {
			return &Mismatch{
				Setup: -1, Phase: "demo", StatementIdx: i, SQL: ps.Text,
				EngineOK: re.OK, RefOK: ro.OK,
				EngineDepth: re.Error != nil && re.Error.DepthExceeded,
				RefDepth:    ro.Err != nil && ro.Err.DepthExceeded,
				EngineErr:   errTextE(re), RefErr: errTextR(ro),
				StateDiff: diffState(e, rf),
			}
		}
		if m := compareStates(-1, "demo", i, ps.Text, re, &ref.Outcome{OK: true}, e, rf); m != nil {
			return m
		}
	}
	return nil
}

func compareStates(setup int, phase string, idx int, sql string,
	re *engine.Result, ro *ref.Outcome, e *engine.DB, rf *ref.DB) *Mismatch {
	eDepth := re.Error != nil && re.Error.DepthExceeded
	rDepth := ro.Err != nil && ro.Err.DepthExceeded
	eBudget := re.Error != nil && re.Error.BudgetExceeded
	rBudget := ro.Err != nil && ro.Err.BudgetExceeded
	if re.OK != ro.OK || eDepth != rDepth || eBudget != rBudget {
		return &Mismatch{
			Setup: setup, Phase: phase, StatementIdx: idx, SQL: sql,
			EngineOK: re.OK, RefOK: ro.OK, EngineDepth: eDepth, RefDepth: rDepth,
			EngineBudget: eBudget, RefBudget: rBudget,
			EngineErr: errTextE(re), RefErr: errTextR(ro), StateDiff: diffState(e, rf),
		}
	}
	if e.TriggerCount() != rf.TriggerCount() {
		return &Mismatch{
			Setup: setup, Phase: phase, StatementIdx: idx, SQL: sql,
			EngineOK: re.OK, RefOK: ro.OK,
			StateDiff: fmt.Sprintf("触发器数量不同 engine=%d ref=%d", e.TriggerCount(), rf.TriggerCount()),
		}
	}
	if d := diffState(e, rf); d != "" {
		return &Mismatch{
			Setup: setup, Phase: phase, StatementIdx: idx, SQL: sql,
			EngineOK: re.OK, RefOK: ro.OK, EngineDepth: eDepth, RefDepth: rDepth,
			EngineErr: errTextE(re), RefErr: errTextR(ro), StateDiff: d,
		}
	}
	return nil
}

func errTextE(r *engine.Result) string {
	if r == nil {
		return "<nil>"
	}
	if r.ParseError != "" {
		return "parse: " + r.ParseError
	}
	if r.Error != nil {
		return r.Error.Error()
	}
	return ""
}

func errTextR(o *ref.Outcome) string {
	if o == nil || o.Err == nil {
		return ""
	}
	return o.Err.Error()
}

func diffState(e *engine.DB, rf *ref.DB) string {
	ec := e.DumpCanonical()
	rc := rf.DumpCanonical()
	names := map[string]bool{}
	for n := range ec {
		names[n] = true
	}
	for n := range rc {
		names[n] = true
	}
	var sorted []string
	for n := range names {
		sorted = append(sorted, n)
	}
	sort.Strings(sorted)
	var b strings.Builder
	for _, n := range sorted {
		el := ec[n]
		rl := rc[n]
		if len(el) != len(rl) {
			fmt.Fprintf(&b, "表 %s 行数不一致: engine=%d ref=%d\n", n, len(el), len(rl))
		}
		m := len(el)
		if len(rl) > m {
			m = len(rl)
		}
		for i := 0; i < m; i++ {
			var a, c string
			if i < len(el) {
				a = el[i]
			} else {
				a = "<missing>"
			}
			if i < len(rl) {
				c = rl[i]
			} else {
				c = "<missing>"
			}
			if a != c {
				fmt.Fprintf(&b, "表 %s 第 %d 行不同:\n  ENGINE: %s\n  REF   : %s\n", n, i, a, c)
			}
		}
	}
	return b.String()
}
