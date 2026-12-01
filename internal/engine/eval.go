package engine

import (
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"triggerdb/internal/lang"
	"triggerdb/internal/model"
)

// EvalEnv is the evaluation context for one expression.
type EvalEnv struct {
	Row      map[string]any            // primary row (target / FROM source)
	RowTable string                    // normalized name of the primary row's table
	Scopes   map[string]map[string]any // "new" / "old" outer trigger rows
}

func norm(s string) string { return strings.ToLower(s) }

func (e *EvalEnv) resolveName(parts []string) (any, error) {
	if len(parts) == 1 {
		if e.Row != nil {
			if v, ok := e.Row[norm(parts[0])]; ok {
				return v, nil
			}
		}
		return nil, fmt.Errorf("未知列 %q", parts[0])
	}
	qual := norm(parts[0])
	col := norm(parts[1])
	if sc, ok := e.Scopes[qual]; ok && sc != nil {
		if v, ok := sc[col]; ok {
			return v, nil
		}
		return nil, fmt.Errorf("作用域 %s 中不存在列 %q", qual, parts[1])
	}
	if e.Row != nil && e.RowTable != "" && qual == norm(e.RowTable) {
		if v, ok := e.Row[col]; ok {
			return v, nil
		}
		return nil, fmt.Errorf("表 %s 中不存在列 %q", e.RowTable, parts[1])
	}
	return nil, fmt.Errorf("无法解析的列引用 %s", strings.Join(parts, "."))
}

// evalExpr evaluates an expression. NULL is represented by nil; comparisons
// involving NULL yield nil (SQL three-valued logic), and evalBool treats
// only literal true as truth.
func evalExpr(ex lang.Expr, env *EvalEnv) (any, error) {
	switch x := ex.(type) {
	case *lang.LitExpr:
		switch x.Kind {
		case lang.LitInt:
			return x.Int, nil
		case lang.LitFloat:
			return x.Float, nil
		case lang.LitString:
			return x.Str, nil
		case lang.LitBool:
			return x.Bool, nil
		default:
			return nil, nil
		}
	case *lang.NameExpr:
		return env.resolveName(x.Parts)
	case *lang.UnaryExpr:
		v, err := evalExpr(x.X, env)
		if err != nil {
			return nil, err
		}
		switch x.Op {
		case "-":
			return negVal(v)
		case "+":
			return v, nil
		case "NOT":
			if v == nil {
				return nil, nil
			}
			b, ok := v.(bool)
			if !ok {
				return nil, fmt.Errorf("NOT 只能作用于布尔值，得到 %s", model.FormatValue(v))
			}
			return !b, nil
		}
		return nil, fmt.Errorf("未知一元运算符 %s", x.Op)
	case *lang.BinaryExpr:
		return evalBinary(x, env)
	case *lang.PredExpr:
		return evalPred(x, env)
	case *lang.CallExpr:
		return evalCall(x, env)
	}
	return nil, fmt.Errorf("不支持的表达式 %T", ex)
}

func evalBool(ex lang.Expr, env *EvalEnv) (bool, error) {
	if ex == nil {
		return true, nil // no WHERE => all rows
	}
	v, err := evalExpr(ex, env)
	if err != nil {
		return false, err
	}
	b, ok := v.(bool)
	return ok && b, nil
}

func negVal(v any) (any, error) {
	switch n := v.(type) {
	case nil:
		return nil, nil
	case int64:
		return -n, nil
	case float64:
		return -n, nil
	default:
		return nil, fmt.Errorf("负号只能作用于数字，得到 %s", model.FormatValue(v))
	}
}

func evalBinary(x *lang.BinaryExpr, env *EvalEnv) (any, error) {
	switch x.Op {
	case "AND":
		lv, err := evalExpr(x.L, env)
		if err != nil {
			return nil, err
		}
		if lb, ok := lv.(bool); ok && !lb {
			return false, nil
		}
		rv, err := evalExpr(x.R, env)
		if err != nil {
			return nil, err
		}
		if rb, ok := rv.(bool); ok && !rb {
			return false, nil
		}
		if lv == nil || rv == nil {
			return nil, nil
		}
		return true, nil
	case "OR":
		lv, err := evalExpr(x.L, env)
		if err != nil {
			return nil, err
		}
		if lb, ok := lv.(bool); ok && lb {
			return true, nil
		}
		rv, err := evalExpr(x.R, env)
		if err != nil {
			return nil, err
		}
		if rb, ok := rv.(bool); ok && rb {
			return true, nil
		}
		if lv == nil || rv == nil {
			return nil, nil
		}
		return false, nil
	case "||":
		lv, err := evalExpr(x.L, env)
		if err != nil {
			return nil, err
		}
		rv, err := evalExpr(x.R, env)
		if err != nil {
			return nil, err
		}
		if lv == nil || rv == nil {
			return nil, nil
		}
		return model.FormatValue(lv) + model.FormatValue(rv), nil
	}

	lv, err := evalExpr(x.L, env)
	if err != nil {
		return nil, err
	}
	rv, err := evalExpr(x.R, env)
	if err != nil {
		return nil, err
	}
	if lv == nil || rv == nil {
		// Comparisons and arithmetic with NULL propagate NULL; arithmetic
		// operators below handle nil explicitly where needed.
		if isCmpOp(x.Op) {
			return nil, nil
		}
		if x.Op == "+" || x.Op == "-" || x.Op == "*" || x.Op == "/" || x.Op == "%" {
			return nil, nil
		}
	}
	if isCmpOp(x.Op) {
		c, err := compareValues(lv, rv)
		if err != nil {
			return nil, err
		}
		switch x.Op {
		case "=":
			return c == 0, nil
		case "<>":
			return c != 0, nil
		case "<":
			return c < 0, nil
		case "<=":
			return c <= 0, nil
		case ">":
			return c > 0, nil
		case ">=":
			return c >= 0, nil
		}
	}
	return evalArith(x.Op, lv, rv)
}

func isCmpOp(op string) bool {
	switch op {
	case "=", "<>", "<", "<=", ">", ">=":
		return true
	}
	return false
}

func evalArith(op string, lv, rv any) (any, error) {
	li, lok := asInt(lv)
	ri, rok := asInt(rv)
	lf, lfok := asFloat(lv)
	rf, rfok := asFloat(rv)
	_ = lf
	_ = rf
	switch op {
	case "+":
		if lok && rok {
			return li + ri, nil
		}
		if lfok && rfok {
			return lf + rf, nil
		}
		return nil, typeArithErr(op, lv, rv)
	case "-":
		if lok && rok {
			return li - ri, nil
		}
		if lfok && rfok {
			return lf - rf, nil
		}
		return nil, typeArithErr(op, lv, rv)
	case "*":
		if lok && rok {
			return li * ri, nil
		}
		if lfok && rfok {
			return lf * rf, nil
		}
		return nil, typeArithErr(op, lv, rv)
	case "/":
		if rfok {
			if rf == 0 {
				return nil, fmt.Errorf("division by zero")
			}
			return lf / rf, nil
		}
		if rok {
			if ri == 0 {
				return nil, fmt.Errorf("division by zero")
			}
			return float64(li) / float64(ri), nil
		}
		return nil, typeArithErr(op, lv, rv)
	case "%":
		if lok && rok {
			if ri == 0 {
				return nil, fmt.Errorf("modulo by zero")
			}
			return li % ri, nil
		}
		return nil, fmt.Errorf("%% 只能用于整数，得到 %s 与 %s", model.FormatValue(lv), model.FormatValue(rv))
	}
	return nil, fmt.Errorf("未知运算符 %s", op)
}

func typeArithErr(op string, a, b any) error {
	return fmt.Errorf("运算符 %s 不能用于 %s 和 %s", op, model.FormatValue(a), model.FormatValue(b))
}

func asInt(v any) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case int:
		return int64(n), true
	}
	return 0, false
}

func asFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int64:
		return float64(n), true
	case int:
		return float64(n), true
	}
	return 0, false
}

// compareValues orders scalars with numeric cross-type equality.
func compareValues(a, b any) (int, error) {
	if a == nil || b == nil {
		return 0, fmt.Errorf("不能与 NULL 比较")
	}
	if af, ok := asFloat(a); ok {
		if bf, ok2 := asFloat(b); ok2 {
			switch {
			case af < bf:
				return -1, nil
			case af > bf:
				return 1, nil
			default:
				return 0, nil
			}
		}
	}
	as, aok := a.(string)
	bs, bok := b.(string)
	if aok && bok {
		return strings.Compare(as, bs), nil
	}
	ab, aok := a.(bool)
	bb, bok := b.(bool)
	if aok && bok {
		if ab == bb {
			return 0, nil
		}
		if !ab {
			return -1, nil
		}
		return 1, nil
	}
	return 0, fmt.Errorf("无法比较 %s(%T) 与 %s(%T)", model.FormatValue(a), a, model.FormatValue(b), b)
}

func evalPred(x *lang.PredExpr, env *EvalEnv) (any, error) {
	switch x.Kind {
	case "IS NULL", "IS NOT NULL":
		v, err := evalExpr(x.X, env)
		if err != nil {
			return nil, err
		}
		isNil := v == nil
		if x.Kind == "IS NULL" {
			return isNil, nil
		}
		return !isNil, nil
	case "LIKE", "NOT LIKE":
		v, err := evalExpr(x.X, env)
		if err != nil {
			return nil, err
		}
		pat, err := evalExpr(x.Y, env)
		if err != nil {
			return nil, err
		}
		if v == nil || pat == nil {
			return nil, nil
		}
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("LIKE 左侧必须是文本，得到 %s", model.FormatValue(v))
		}
		p, ok := pat.(string)
		if !ok {
			return nil, fmt.Errorf("LIKE 模式必须是文本")
		}
		m := likeMatch(strings.ToLower(s), strings.ToLower(p))
		if x.Kind == "NOT LIKE" {
			return !m, nil
		}
		return m, nil
	case "IN", "NOT IN":
		v, err := evalExpr(x.X, env)
		if err != nil {
			return nil, err
		}
		if v == nil {
			return nil, nil
		}
		matched := false
		for _, le := range x.List {
			lv, err := evalExpr(le, env)
			if err != nil {
				return nil, err
			}
			if lv == nil {
				continue
			}
			if c, err := compareValues(v, lv); err == nil && c == 0 {
				matched = true
				break
			}
		}
		if x.Kind == "NOT IN" {
			return !matched, nil
		}
		return matched, nil
	}
	return nil, fmt.Errorf("未知谓词 %s", x.Kind)
}

// likeMatch implements SQL LIKE with % and _ (case folded by caller).
func likeMatch(s, pat string) bool {
	rs := []rune(s)
	rp := []rune(pat)
	var rec func(i, j int) bool
	rec = func(i, j int) bool {
		for j < len(rp) {
			if rp[j] == '%' {
				// collapse consecutive %
				for j < len(rp) && rp[j] == '%' {
					j++
				}
				if j == len(rp) {
					return true
				}
				for k := i; k <= len(rs); k++ {
					if rec(k, j) {
						return true
					}
				}
				return false
			}
			if i >= len(rs) {
				return false
			}
			if rp[j] == '_' || rp[j] == rs[i] {
				i++
				j++
				continue
			}
			return false
		}
		return i == len(rs)
	}
	return rec(0, 0)
}

func evalCall(x *lang.CallExpr, env *EvalEnv) (any, error) {
	args := make([]any, 0, len(x.Args))
	for _, a := range x.Args {
		v, err := evalExpr(a, env)
		if err != nil {
			return nil, err
		}
		args = append(args, v)
	}
	switch x.Name {
	case "COALESCE":
		for _, v := range args {
			if v != nil {
				return v, nil
			}
		}
		return nil, nil
	case "LENGTH":
		if len(args) != 1 {
			return nil, fmt.Errorf("LENGTH 需要 1 个参数")
		}
		s, ok := args[0].(string)
		if !ok {
			return nil, fmt.Errorf("LENGTH 参数必须是文本")
		}
		return int64(utf8.RuneCountInString(s)), nil
	case "UPPER":
		return strings.ToUpper(asString(args[0])), nil
	case "LOWER":
		return strings.ToLower(asString(args[0])), nil
	case "CONCAT":
		var b strings.Builder
		for _, v := range args {
			if v != nil {
				b.WriteString(model.FormatValue(v))
			}
		}
		return b.String(), nil
	case "ABS":
		if len(args) != 1 {
			return nil, fmt.Errorf("ABS 需要 1 个参数")
		}
		switch n := args[0].(type) {
		case int64:
			if n < 0 {
				return -n, nil
			}
			return n, nil
		case float64:
			return math.Abs(n), nil
		case nil:
			return nil, nil
		default:
			return nil, fmt.Errorf("ABS 参数必须是数字")
		}
	case "ROUND":
		if len(args) < 1 || len(args) > 2 {
			return nil, fmt.Errorf("ROUND 需要 1 或 2 个参数")
		}
		f, ok := asFloat(args[0])
		if !ok {
			return nil, fmt.Errorf("ROUND 第一个参数必须是数字")
		}
		n := 0
		if len(args) == 2 && args[1] != nil {
			ni, ok := asInt(args[1])
			if !ok {
				return nil, fmt.Errorf("ROUND 小数位数必须是整数")
			}
			n = int(ni)
		}
		if n < 0 {
			n = 0
		}
		pow := math.Pow10(n)
		return math.Round(f*pow) / pow, nil
	case "CURRENT_TIMESTAMP":
		return time.Now().Format("2006-01-02 15:04:05"), nil
	case "STR":
		return model.FormatValue(args[0]), nil
	default:
		return nil, fmt.Errorf("未知函数 %s", x.Name)
	}
}

func asString(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return model.FormatValue(v)
}
