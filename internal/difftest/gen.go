// Package difftest contains the fixed-seed randomized differential harness:
// it generates hundreds of table/trigger layouts and thousands of DML
// statements, then runs every statement through both the production engine
// and the independent reference implementation and compares all table
// contents plus success/failure after each statement.
package difftest

import (
	"fmt"
	"math/rand"
	"strconv"
	"strings"

	"triggerdb/internal/lang"
	"triggerdb/internal/model"
)

type GenCol struct {
	Name string
	Type model.ColType
}

type GenTable struct {
	Name  string
	Cols  []GenCol
	Known []map[string]any // rows already inserted by the generator (for predicates)
}

type Setup struct {
	Index    int
	Seed     int64
	Cfg      model.Config
	Tables   []*GenTable
	DDL      []string
	SeedSQL  []string
	TrigSQL  []string
	Workload []string
}

type Options struct {
	MasterSeed int64
	Setups     int
	Workload   int // statements per setup
}

// GenSetup builds one self-contained randomized database scenario.
func GenSetup(index int, master *rand.Rand, workloadN int) *Setup {
	seed := master.Int63()
	rng := rand.New(rand.NewSource(seed))
	s := &Setup{Index: index, Seed: seed}
	s.Cfg = model.Config{
		MaxDepth:          []int{3, 4, 5, 6, 8, 12, 32}[rng.Intn(7)],
		SameValueAsChange: rng.Intn(2) == 0,
		MaxWork:           []int{300, 600, 1200, 2500, 6000, 20000}[rng.Intn(6)],
	}.WithDefaults()

	cn := rng.Intn(4) == 0 // occasional Chinese identifiers
	tPre := "t"
	cPre := "c"
	if cn {
		tPre = "表"
		cPre = "列"
	}
	nTables := 2 + rng.Intn(4) // 2..5
	for ti := 0; ti < nTables; ti++ {
		t := &GenTable{Name: fmt.Sprintf("%s%d", tPre, ti)}
		nCols := 2 + rng.Intn(4) // 2..5
		for ci := 0; ci < nCols; ci++ {
			tr := rng.Float64()
			ct := model.TypeText
			switch {
			case tr < 0.42:
				ct = model.TypeInt
			case tr < 0.68:
				ct = model.TypeReal
			case tr < 0.93:
				ct = model.TypeText
			default:
				ct = model.TypeBool
			}
			t.Cols = append(t.Cols, GenCol{Name: fmt.Sprintf("%s%d", cPre, ci), Type: ct})
		}
		s.Tables = append(s.Tables, t)
		var colDefs []string
		for _, c := range t.Cols {
			colDefs = append(colDefs, fmt.Sprintf("%s %s", c.Name, typeSQL(c.Type)))
		}
		s.DDL = append(s.DDL, fmt.Sprintf("CREATE TABLE %s (%s)", t.Name, strings.Join(colDefs, ", ")))

		// seed rows
		nRows := 1 + rng.Intn(5)
		for ri := 0; ri < nRows; ri++ {
			vals := make([]any, len(t.Cols))
			row := map[string]any{}
			cols := make([]string, len(t.Cols))
			for ci, c := range t.Cols {
				v := genValue(rng, c.Type)
				vals[ci] = v
				row[strings.ToLower(c.Name)] = v
				cols[ci] = c.Name
			}
			s.SeedSQL = append(s.SeedSQL, fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)",
				t.Name, strings.Join(cols, ", "), renderVals(vals)))
			t.Known = append(t.Known, row)
		}
	}

	// triggers
	nTrig := 4 + rng.Intn(7) // 4..10
	for k := 0; k < nTrig; k++ {
		s.TrigSQL = append(s.TrigSQL, genTrigger(rng, s.Tables, k))
	}

	// workload
	for w := 0; w < workloadN; w++ {
		s.Workload = append(s.Workload, genWorkloadStatement(rng, s.Tables))
	}
	return s
}

func typeSQL(t model.ColType) string {
	switch t {
	case model.TypeInt:
		return "INT"
	case model.TypeReal:
		return "REAL"
	case model.TypeBool:
		return "BOOL"
	default:
		return "TEXT"
	}
}

func genValue(rng *rand.Rand, t model.ColType) any {
	switch t {
	case model.TypeInt:
		return int64(rng.Intn(21) - 10)
	case model.TypeReal:
		return float64(rng.Intn(201)-100) / 2.0
	case model.TypeBool:
		return rng.Intn(2) == 0
	default:
		pool := []string{"a", "b", "c", "x", "y", "loose", "tight", "ok", "bad", "虫草", "甲", "乙"}
		if rng.Intn(3) == 0 {
			return fmt.Sprintf("v%d", rng.Intn(6))
		}
		return pool[rng.Intn(len(pool))]
	}
}

func renderLit(v any) string {
	switch x := v.(type) {
	case nil:
		return "NULL"
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64)
	case bool:
		if x {
			return "TRUE"
		}
		return "FALSE"
	case string:
		return "'" + strings.ReplaceAll(x, "'", "''") + "'"
	}
	return fmt.Sprintf("%v", v)
}

func renderVals(vals []any) string {
	parts := make([]string, len(vals))
	for i, v := range vals {
		parts[i] = renderLit(v)
	}
	return strings.Join(parts, ", ")
}

func findCol(t *GenTable, ct model.ColType) *GenCol {
	for i := range t.Cols {
		if t.Cols[i].Type == ct {
			return &t.Cols[i]
		}
	}
	return nil
}

// genPredicate builds a WHERE expression on table t.
// outerQual/outerT enable references like NEW.col / OLD.col (row triggers).
func genPredicate(rng *rand.Rand, t *GenTable, outerQual string, outerT *GenTable) string {
	mode := rng.Intn(4)
	switch mode {
	case 0: // equality on a known row
		if len(t.Known) > 0 {
			row := t.Known[rng.Intn(len(t.Known))]
			c := t.Cols[rng.Intn(len(t.Cols))]
			if v, ok := row[strings.ToLower(c.Name)]; ok {
				return fmt.Sprintf("%s = %s", c.Name, renderLit(v))
			}
		}
		return "1 = 1"
	case 1: // random comparison on a random column
		c := t.Cols[rng.Intn(len(t.Cols))]
		op := []string{"=", "<>", ">", "<", ">=", "<="}[rng.Intn(6)]
		return fmt.Sprintf("%s %s %s", c.Name, op, renderLit(genValue(rng, c.Type)))
	case 2: // outer trigger row reference
		if outerQual != "" && outerT != nil {
			c := t.Cols[rng.Intn(len(t.Cols))]
			if sc := findCol(outerT, c.Type); sc != nil {
				return fmt.Sprintf("%s = %s.%s", c.Name, outerQual, sc.Name)
			}
		}
		return "1 = 1"
	default: // LIKE / IS NULL-ish for text
		c := t.Cols[rng.Intn(len(t.Cols))]
		if c.Type == model.TypeText && rng.Intn(2) == 0 {
			return fmt.Sprintf("%s LIKE '%%%s%%'", c.Name, []string{"a", "v", "虫", "o"}[rng.Intn(4)])
		}
		if rng.Intn(2) == 0 {
			return fmt.Sprintf("%s IS NOT NULL", c.Name)
		}
		return fmt.Sprintf("%s = %s", c.Name, renderLit(genValue(rng, c.Type)))
	}
}

func genAction(rng *rand.Rand, tables []*GenTable, owner *GenTable, rowCtx bool, refQual string) string {
	kind := rng.Intn(4)
	switch kind {
	case 0: // INSERT literal (sometimes copied from trigger row)
		u := tables[rng.Intn(len(tables))]
		cols := make([]string, len(u.Cols))
		vals := make([]string, len(u.Cols))
		for i, c := range u.Cols {
			cols[i] = c.Name
			if rowCtx && rng.Intn(100) < 35 {
				if sc := findCol(owner, c.Type); sc != nil {
					vals[i] = fmt.Sprintf("%s.%s", refQual, sc.Name)
					continue
				}
			}
			vals[i] = renderLit(genValue(rng, c.Type))
		}
		return fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)", u.Name, strings.Join(cols, ", "), strings.Join(vals, ", "))
	case 1: // UPDATE
		u := tables[rng.Intn(len(tables))]
		nAssign := 1 + rng.Intn(2)
		if nAssign > len(u.Cols) {
			nAssign = len(u.Cols)
		}
		perm := rng.Perm(len(u.Cols))
		var assigns []string
		for i := 0; i < nAssign; i++ {
			c := u.Cols[perm[i]]
			switch rng.Intn(4) {
			case 0: // self increment
				if c.Type == model.TypeInt {
					assigns = append(assigns, fmt.Sprintf("%s = %s + %d", c.Name, c.Name, rng.Intn(5)+1))
				} else if c.Type == model.TypeReal {
					assigns = append(assigns, fmt.Sprintf("%s = %s + %s", c.Name, c.Name, renderLit(float64(rng.Intn(10)+1)/2)))
				} else {
					assigns = append(assigns, fmt.Sprintf("%s = %s", c.Name, renderLit(genValue(rng, c.Type))))
				}
			case 1: // same-value assignment
				assigns = append(assigns, fmt.Sprintf("%s = %s", c.Name, c.Name))
			case 2: // copy from trigger row
				if rowCtx {
					if sc := findCol(owner, c.Type); sc != nil {
						assigns = append(assigns, fmt.Sprintf("%s = %s.%s", c.Name, refQual, sc.Name))
						continue
					}
				}
				assigns = append(assigns, fmt.Sprintf("%s = %s", c.Name, renderLit(genValue(rng, c.Type))))
			default:
				assigns = append(assigns, fmt.Sprintf("%s = %s", c.Name, renderLit(genValue(rng, c.Type))))
			}
		}
		where := genPredicate(rng, u, "", nil)
		if rowCtx && rng.Intn(100) < 30 {
			where = genPredicate(rng, u, refQual, owner)
		}
		return fmt.Sprintf("UPDATE %s SET %s WHERE %s", u.Name, strings.Join(assigns, ", "), where)
	case 2: // DELETE
		u := tables[rng.Intn(len(tables))]
		where := genPredicate(rng, u, "", nil)
		if rowCtx && rng.Intn(100) < 30 {
			where = genPredicate(rng, u, refQual, owner)
		}
		if rng.Intn(100) < 15 {
			return fmt.Sprintf("DELETE FROM %s", u.Name)
		}
		return fmt.Sprintf("DELETE FROM %s WHERE %s", u.Name, where)
	default: // INSERT ... SELECT from a view or table
		u := tables[rng.Intn(len(tables))]
		type srcSchema struct {
			name    string
			cols    []GenCol
			virtual bool
		}
		var src srcSchema
		if rng.Intn(100) < 65 {
			views := []string{"BEFORE", "CURRENT", "OLD_ROWS", "NEW_ROWS"}
			src = srcSchema{name: views[rng.Intn(len(views))], cols: owner.Cols, virtual: true}
		} else {
			v := tables[rng.Intn(len(tables))]
			src = srcSchema{name: v.Name, cols: v.Cols}
		}
		var items []string
		for _, uc := range u.Cols {
			if sc := findCol(&GenTable{Cols: src.cols}, uc.Type); sc != nil && rng.Intn(100) < 70 {
				items = append(items, sc.Name)
			} else {
				items = append(items, renderLit(genValue(rng, uc.Type)))
			}
		}
		sql := fmt.Sprintf("INSERT INTO %s (%s) SELECT %s FROM %s",
			u.Name, colNames(u.Cols), strings.Join(items, ", "), src.name)
		if rng.Intn(100) < 50 {
			// predicate on source columns only
			c := src.cols[rng.Intn(len(src.cols))]
			sql += fmt.Sprintf(" WHERE %s %s %s", c.Name,
				[]string{"=", ">", "<", "<>", ">=", "<="}[rng.Intn(6)], renderLit(genValue(rng, c.Type)))
		}
		return sql
	}
}

func colNames(cols []GenCol) string {
	parts := make([]string, len(cols))
	for i, c := range cols {
		parts[i] = c.Name
	}
	return strings.Join(parts, ", ")
}

func phaseSQL(p lang.Phase) string {
	switch p {
	case lang.PhaseBeforeStmt:
		return "BEFORE STATEMENT"
	case lang.PhaseBeforeRow:
		return "BEFORE ROW"
	case lang.PhaseAfterRow:
		return "AFTER ROW"
	case lang.PhaseAfterStmt:
		return "AFTER STATEMENT"
	}
	return string(p)
}

func genTrigger(rng *rand.Rand, tables []*GenTable, k int) string {
	owner := tables[rng.Intn(len(tables))]
	phases := []lang.Phase{lang.PhaseBeforeStmt, lang.PhaseBeforeRow, lang.PhaseAfterRow, lang.PhaseAfterStmt}
	phase := phases[rng.Intn(len(phases))]
	var event lang.Event
	if phase.RowLevel() {
		event = []lang.Event{lang.EvInsert, lang.EvUpdate, lang.EvDelete}[rng.Intn(3)]
	} else {
		event = []lang.Event{lang.EvInsert, lang.EvUpdate, lang.EvDelete, lang.EvTruncate}[rng.Intn(4)]
	}
	order := []int{1, 2, 5, 100}[rng.Intn(4)]
	if rng.Intn(3) == 0 {
		order = rng.Intn(20)
	}
	var header strings.Builder
	fmt.Fprintf(&header, "CREATE TRIGGER trg_%d ORDER %d %s %s ON %s", k, order, phaseSQL(phase), event, owner.Name)

	rowCtx := phase.RowLevel()
	refQual := "NEW"
	switch event {
	case lang.EvInsert:
		refQual = "NEW"
	case lang.EvDelete:
		refQual = "OLD"
	case lang.EvUpdate:
		if rng.Intn(2) == 0 {
			refQual = "NEW"
		} else {
			refQual = "OLD"
		}
	}

	if event == lang.EvUpdate && rowCtx && rng.Intn(100) < 70 {
		n := 1 + rng.Intn(2)
		if n > len(owner.Cols) {
			n = len(owner.Cols)
		}
		picks := rng.Perm(len(owner.Cols))[:n]
		var of []string
		for _, pi := range picks {
			of = append(of, owner.Cols[pi].Name)
		}
		fmt.Fprintf(&header, " OF %s", strings.Join(of, ", "))
	}

	if rowCtx && rng.Intn(100) < 45 {
		conds := []string{genPredicate(rng, owner, refQual, owner)}
		if rng.Intn(100) < 30 {
			conds = append(conds, genPredicate(rng, owner, refQual, owner))
		}
		fmt.Fprintf(&header, " WHEN %s", strings.Join(conds, " AND "))
	}

	var body []string
	if rng.Intn(100) < 10 {
		body = []string{fmt.Sprintf("SIGNAL 'gen_signal_%d'", k)}
	} else {
		nAct := 1 + rng.Intn(2)
		if rng.Intn(100) < 20 {
			nAct = 3
		}
		for a := 0; a < nAct; a++ {
			body = append(body, genAction(rng, tables, owner, rowCtx, refQual))
		}
	}
	return header.String() + " BEGIN " + strings.Join(body, "; ") + " END"
}

// genWorkloadStatement produces one mutating statement for the workload.
func genWorkloadStatement(rng *rand.Rand, tables []*GenTable) string {
	r := rng.Float64()
	switch {
	case r < 0.30: // INSERT
		t := tables[rng.Intn(len(tables))]
		vals := make([]any, len(t.Cols))
		row := map[string]any{}
		for i, c := range t.Cols {
			v := genValue(rng, c.Type)
			vals[i] = v
			row[strings.ToLower(c.Name)] = v
		}
		t.Known = append(t.Known, row)
		return fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)", t.Name, colNames(t.Cols), renderVals(vals))
	case r < 0.65: // UPDATE
		t := tables[rng.Intn(len(tables))]
		nAssign := 1 + rng.Intn(2)
		perm := rng.Perm(len(t.Cols))
		var assigns []string
		for i := 0; i < nAssign && i < len(t.Cols); i++ {
			c := t.Cols[perm[i]]
			switch rng.Intn(3) {
			case 0:
				if c.Type == model.TypeInt {
					assigns = append(assigns, fmt.Sprintf("%s = %s + %d", c.Name, c.Name, rng.Intn(5)+1))
				} else if c.Type == model.TypeReal {
					assigns = append(assigns, fmt.Sprintf("%s = %s + %s", c.Name, c.Name, renderLit(float64(rng.Intn(10)+1)/2)))
				} else {
					assigns = append(assigns, fmt.Sprintf("%s = %s", c.Name, renderLit(genValue(rng, c.Type))))
				}
			case 1:
				assigns = append(assigns, fmt.Sprintf("%s = %s", c.Name, c.Name))
			default:
				assigns = append(assigns, fmt.Sprintf("%s = %s", c.Name, renderLit(genValue(rng, c.Type))))
			}
		}
		where := genPredicate(rng, t, "", nil)
		return fmt.Sprintf("UPDATE %s SET %s WHERE %s", t.Name, strings.Join(assigns, ", "), where)
	case r < 0.85: // DELETE
		t := tables[rng.Intn(len(tables))]
		if rng.Intn(100) < 18 {
			return fmt.Sprintf("DELETE FROM %s", t.Name)
		}
		return fmt.Sprintf("DELETE FROM %s WHERE %s", t.Name, genPredicate(rng, t, "", nil))
	case r < 0.95: // TRUNCATE
		t := tables[rng.Intn(len(tables))]
		return fmt.Sprintf("TRUNCATE TABLE %s", t.Name)
	default: // division by zero runtime error
		t := tables[rng.Intn(len(tables))]
		var num *GenCol
		for i := range t.Cols {
			if t.Cols[i].Type == model.TypeInt || t.Cols[i].Type == model.TypeReal {
				num = &t.Cols[i]
				break
			}
		}
		if num == nil {
			return fmt.Sprintf("SIGNAL 'forced_error_%d'", rng.Intn(100000))
		}
		return fmt.Sprintf("UPDATE %s SET %s = %s / 0 WHERE 1 = 1", t.Name, num.Name, num.Name)
	}
}
