// Package model holds the shared data types, value rules and error chain
// used by both the production engine and the independent reference impl.
package model

import (
	"fmt"
	"strconv"
	"strings"
)

// Value is one of: nil, int64, float64, string, bool.
type Value = any

type ColType string

const (
	TypeInt  ColType = "INT"
	TypeText ColType = "TEXT"
	TypeReal ColType = "REAL"
	TypeBool ColType = "BOOL"
)

// NormalizeType maps the many SQL-ish type spellings accepted by CREATE TABLE.
func NormalizeType(s string) ColType {
	switch strings.ToUpper(strings.TrimSpace(s)) {
	case "INT", "INTEGER", "BIGINT", "SMALLINT", "TINYINT", "NUMBER":
		return TypeInt
	case "REAL", "FLOAT", "DOUBLE", "DOUBLE PRECISION", "DECIMAL", "NUMERIC":
		return TypeReal
	case "TEXT", "VARCHAR", "CHAR", "CLOB", "STRING", "NVARCHAR":
		return TypeText
	case "BOOL", "BOOLEAN", "BIT":
		return TypeBool
	default:
		return TypeText
	}
}

type Column struct {
	Name string  `json:"name"`
	Type ColType `json:"type"`
}

type Row struct {
	RID  int64          `json:"rid"`
	Vals map[string]any `json:"vals"`
}

func (r *Row) Copy() *Row {
	v := make(map[string]any, len(r.Vals))
	for k, val := range r.Vals {
		v[k] = val // scalars only
	}
	return &Row{RID: r.RID, Vals: v}
}

// Table is an ordered collection of rows with a fixed column schema.
// Rows are kept in RID ascending order; deletions remove the slice entry.
type Table struct {
	Name    string   `json:"name"`
	Columns []Column `json:"columns"`
	Rows    []*Row   `json:"rows"`
	NextRID int64    `json:"-"`
}

// Config is per-database execution configuration.
type Config struct {
	MaxDepth          int  `json:"maxDepth"`
	SameValueAsChange bool `json:"sameValueChange"`
	// MaxWork is the per-top-level-statement budget of work units
	// (trigger evaluations + row mutations). It caps wide fan-out bombs that
	// a depth limit alone cannot bound. 0 => DefaultMaxWork.
	MaxWork int `json:"maxWork"`
}

const DefaultMaxDepth = 32
const DefaultMaxWork = 20000

func DefaultConfig() Config {
	return Config{MaxDepth: DefaultMaxDepth, SameValueAsChange: false, MaxWork: DefaultMaxWork}
}

func (c Config) WithDefaults() Config {
	if c.MaxDepth <= 0 {
		c.MaxDepth = DefaultMaxDepth
	}
	if c.MaxWork <= 0 {
		c.MaxWork = DefaultMaxWork
	}
	return c
}

// ValuesEqual implements the "same value?" rule used by the OF-column filter.
// int64(1) and float64(1.0) are equal; NULL equals NULL.
func ValuesEqual(a, b any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	switch av := a.(type) {
	case int64:
		switch bv := b.(type) {
		case int64:
			return av == bv
		case float64:
			return float64(av) == bv
		}
	case float64:
		switch bv := b.(type) {
		case float64:
			return av == bv
		case int64:
			return av == float64(bv)
		}
	case string:
		bs, ok := b.(string)
		return ok && av == bs
	case bool:
		bb, ok := b.(bool)
		return ok && av == bb
	}
	return fmt.Sprintf("%v", a) == fmt.Sprintf("%v", b)
}

// CanonValue renders a value with a type tag so int 1 and float 1 stay distinct
// in differential comparison.
func CanonValue(v any) string {
	switch x := v.(type) {
	case nil:
		return "NULL"
	case int64:
		return "i:" + strconv.FormatInt(x, 10)
	case int:
		return "i:" + strconv.Itoa(x)
	case float64:
		return "f:" + strconv.FormatFloat(x, 'g', -1, 64)
	case string:
		return "s:" + strconv.Quote(x)
	case bool:
		if x {
			return "b:true"
		}
		return "b:false"
	default:
		return "?" + fmt.Sprintf("%T:%v", v, v)
	}
}

// FormatValue is the human-facing rendering of a scalar.
func FormatValue(v any) string {
	switch x := v.(type) {
	case nil:
		return "NULL"
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64)
	case string:
		return x
	case bool:
		if x {
			return "true"
		}
		return "false"
	default:
		return fmt.Sprintf("%v", v)
	}
}

// Coerce converts an evaluated value into the column's declared type.
func Coerce(v any, t ColType) (any, error) {
	if v == nil {
		return nil, nil
	}
	switch t {
	case TypeInt:
		switch x := v.(type) {
		case int64:
			return x, nil
		case int:
			return int64(x), nil
		case float64:
			if x == mathTrunc(x) {
				return int64(x), nil
			}
			return nil, fmt.Errorf("不能把非整数 %s 存入 INT 列", FormatValue(v))
		case string:
			if n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64); err == nil {
				return n, nil
			}
			return nil, fmt.Errorf("不能把文本 %q 存入 INT 列", x)
		case bool:
			if x {
				return int64(1), nil
			}
			return int64(0), nil
		}
	case TypeReal:
		switch x := v.(type) {
		case float64:
			return x, nil
		case int64:
			return float64(x), nil
		case int:
			return float64(x), nil
		case string:
			if f, err := strconv.ParseFloat(strings.TrimSpace(x), 64); err == nil {
				return f, nil
			}
			return nil, fmt.Errorf("不能把文本 %q 存入 REAL 列", x)
		case bool:
			if x {
				return 1.0, nil
			}
			return 0.0, nil
		}
	case TypeBool:
		switch x := v.(type) {
		case bool:
			return x, nil
		case int64:
			return x != 0, nil
		case float64:
			return x != 0, nil
		case string:
			switch strings.ToLower(x) {
			case "true", "1", "yes":
				return true, nil
			case "false", "0", "no", "":
				return false, nil
			}
			return nil, fmt.Errorf("不能把文本 %q 存入 BOOL 列", x)
		}
	case TypeText:
		return FormatValue(v), nil
	}
	return v, nil
}

func mathTrunc(f float64) float64 {
	return float64(int64(f))
}

// ChainLink is one hop in the causation chain of an error.
type ChainLink struct {
	Layer     int            `json:"layer"`
	Kind      string         `json:"kind"` // user-stmt | trigger-stmt | trigger | row | depth
	Statement string         `json:"statement,omitempty"`
	Trigger   string         `json:"trigger,omitempty"`
	Phase     string         `json:"phase,omitempty"`
	Event     string         `json:"event,omitempty"`
	Table     string         `json:"table,omitempty"`
	Order     int            `json:"order,omitempty"`
	RID       int64          `json:"rid,omitempty"`
	Row       map[string]any `json:"row,omitempty"`
	Note      string         `json:"note,omitempty"`
}

// ChainError carries the full trigger chain for requirement 6.
type ChainError struct {
	Message        string      `json:"message"`
	Chain          []ChainLink `json:"chain"`
	DepthExceeded  bool        `json:"depthExceeded"`
	BudgetExceeded bool        `json:"budgetExceeded,omitempty"`
	Limit          int         `json:"limit,omitempty"`
	AtLayer        int         `json:"atLayer,omitempty"`
	WorkUsed       int         `json:"workUsed,omitempty"`
}

func (e *ChainError) Error() string {
	var b strings.Builder
	b.WriteString(e.Message)
	if e.DepthExceeded {
		fmt.Fprintf(&b, "（嵌套深度上限 %d，在第 %d 层溢出）", e.Limit, e.AtLayer)
	}
	if e.BudgetExceeded {
		fmt.Fprintf(&b, "（执行步数预算上限 %d，已用 %d）", e.Limit, e.WorkUsed)
	}
	if len(e.Chain) > 0 {
		b.WriteString("\n触发链:\n")
		for i, l := range e.Chain {
			fmt.Fprintf(&b, "  %d. %s\n", i+1, LinkSummary(l))
		}
	}
	return b.String()
}

// LinkSummary renders one chain hop for logs and tests.
func LinkSummary(l ChainLink) string {
	switch l.Kind {
	case "user-stmt":
		return fmt.Sprintf("[第%d层·用户语句] %s", l.Layer, l.Statement)
	case "trigger-stmt":
		return fmt.Sprintf("[第%d层·触发器内语句] %s", l.Layer, l.Statement)
	case "trigger":
		row := ""
		if l.RID != 0 || len(l.Row) > 0 {
			row = fmt.Sprintf("，第 %d 行", l.RID)
		}
		return fmt.Sprintf("[触发器 %s] %s %s ON %s(ORDER=%d%s)", l.Trigger, l.Phase, l.Event, l.Table, l.Order, row)
	case "row":
		return fmt.Sprintf("[第%d层·行 %d @ %s] %s", l.Layer, l.RID, l.Table, l.Note)
	case "depth":
		return fmt.Sprintf("[第%d层·深度溢出] %s", l.Layer, l.Note)
	default:
		return l.Note
	}
}

// CanonRow renders one row in a table's column order.
func CanonRow(cols []Column, r *Row) string {
	parts := make([]string, 0, len(cols)+1)
	parts = append(parts, fmt.Sprintf("rid=%d", r.RID))
	for _, c := range cols {
		parts = append(parts, c.Name+"="+CanonValue(r.Vals[c.Name]))
	}
	return strings.Join(parts, "|")
}
