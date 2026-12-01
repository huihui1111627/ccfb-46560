// Package ref is the independent step-by-step reference implementation of the
// trigger rules in SPEC.md. It shares only the parser/AST (the language
// contract) and the pure value primitives in model; its evaluator and
// execution loop are written separately and deliberately straightforward.
package ref

import (
	"fmt"
	"math"
	"strings"
	"unicode/utf8"

	"triggerdb/internal/lang"
	"triggerdb/internal/model"
)

// rEnv is the reference evaluation environment.
type rEnv struct {
	row      map[string]any
	rowTable string
	oldRow   map[string]any
	newRow   map[string]any
}

func rNorm(s string) string { return strings.ToLower(s) }

func (e *rEnv) resolve(parts []string) (any, error) {
	if len(parts) == 1 {
		if e.row != nil {
			if v, ok := e.row[rNorm(parts[0])]; ok {
				return v, nil
			}
		}
		return nil, fmt.Errorf("未知列 %q", parts[0])
	}
	q := rNorm(parts[0])
	c := rNorm(parts[1])
	if q == "old" && e.oldRow != nil {
		if v, ok := e.oldRow[c]; ok {
			return v, nil
		}
		return nil, fmt.Errorf("OLD 中无列 %q", parts[1])
	}
	if q == "new" && e.newRow != nil {
		if v, ok := e.newRow[c]; ok {
			return v, nil
		}
		return nil, fmt.Errorf("NEW 中无列 %q", parts[1])
	}
	if e.row != nil && e.rowTable != "" && q == rNorm(e.rowTable) {
		if v, ok := e.row[c]; ok {
			return v, nil
		}
		return nil, fmt.Errorf("表 %s 无列 %q", e.rowTable, parts[1])
	}
	return nil, fmt.Errorf("无法解析引用 %s", strings.Join(parts, "."))
}

func rEval(ex lang.Expr, e *rEnv) (any, error) {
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
		}
		return nil, nil
	case *lang.NameExpr:
		return e.resolve(x.Parts)
	case *lang.UnaryExpr:
		v, err := rEval(x.X, e)
		if err != nil {
			return nil, err
		}
		switch x.Op {
		case "-":
			switch n := v.(type) {
			case nil:
				return nil, nil
			case int64:
				return -n, nil
			case float64:
				return -n, nil
			default:
				return nil, fmt.Errorf("负号需要数字")
			}
		case "+":
			return v, nil
		case "NOT":
			if v == nil {
				return nil, nil
			}
			b, ok := v.(bool)
			if !ok {
				return nil, fmt.Errorf("NOT 需要布尔值")
			}
			return !b, nil
		}
	case *lang.BinaryExpr:
		return rBinary(x, e)
	case *lang.PredExpr:
		return rPred(x, e)
	case *lang.CallExpr:
		return rCall(x, e)
	}
	return nil, fmt.Errorf("参照实现不支持的表达式 %T", ex)
}

func rTruth(ex lang.Expr, e *rEnv) (bool, error) {
	if ex == nil {
		return true, nil
	}
	v, err := rEval(ex, e)
	if err != nil {
		return false, err
	}
	b, ok := v.(bool)
	return ok && b, nil
}

func rBinary(x *lang.BinaryExpr, e *rEnv) (any, error) {
	if x.Op == "AND" || x.Op == "OR" {
		lv, err := rEval(x.L, e)
		if err != nil {
			return nil, err
		}
		if x.Op == "AND" {
			if b, ok := lv.(bool); ok && !b {
				return false, nil
			}
			rv, err := rEval(x.R, e)
			if err != nil {
				return nil, err
			}
			if b, ok := rv.(bool); ok && !b {
				return false, nil
			}
			if lv == nil || rv == nil {
				return nil, nil
			}
			return true, nil
		}
		if b, ok := lv.(bool); ok && b {
			return true, nil
		}
		rv, err := rEval(x.R, e)
		if err != nil {
			return nil, err
		}
		if b, ok := rv.(bool); ok && b {
			return true, nil
		}
		if lv == nil || rv == nil {
			return nil, nil
		}
		return false, nil
	}
	lv, err := rEval(x.L, e)
	if err != nil {
		return nil, err
	}
	rv, err := rEval(x.R, e)
	if err != nil {
		return nil, err
	}
	if x.Op == "||" {
		if lv == nil || rv == nil {
			return nil, nil
		}
		return model.FormatValue(lv) + model.FormatValue(rv), nil
	}
	if rIsCmp(x.Op) {
		if lv == nil || rv == nil {
			return nil, nil
		}
		c, err := rCmp(lv, rv)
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
	return rArith(x.Op, lv, rv)
}

func rIsCmp(op string) bool {
	return op == "=" || op == "<>" || op == "<" || op == "<=" || op == ">" || op == ">="
}

func rCmp(a, b any) (int, error) {
	af, aNum := rFloat(a)
	bf, bNum := rFloat(b)
	if aNum && bNum {
		if af < bf {
			return -1, nil
		}
		if af > bf {
			return 1, nil
		}
		return 0, nil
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
	return 0, fmt.Errorf("无法比较 %v 与 %v", a, b)
}

func rInt(v any) (int64, bool) {
	n, ok := v.(int64)
	return n, ok
}

func rFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int64:
		return float64(n), true
	}
	return 0, false
}

func rArith(op string, a, b any) (any, error) {
	ai, aiOk := rInt(a)
	bi, biOk := rInt(b)
	af, afOk := rFloat(a)
	bf, bfOk := rFloat(b)
	switch op {
	case "+":
		if aiOk && biOk {
			return ai + bi, nil
		}
		if afOk && bfOk {
			return af + bf, nil
		}
	case "-":
		if aiOk && biOk {
			return ai - bi, nil
		}
		if afOk && bfOk {
			return af - bf, nil
		}
	case "*":
		if aiOk && biOk {
			return ai * bi, nil
		}
		if afOk && bfOk {
			return af * bf, nil
		}
	case "/":
		if bfOk {
			if bf == 0 {
				return nil, fmt.Errorf("division by zero")
			}
			return af / bf, nil
		}
		if biOk {
			if bi == 0 {
				return nil, fmt.Errorf("division by zero")
			}
			return float64(ai) / float64(bi), nil
		}
	case "%":
		if aiOk && biOk {
			if bi == 0 {
				return nil, fmt.Errorf("modulo by zero")
			}
			return ai % bi, nil
		}
		return nil, fmt.Errorf("%% 需要整数")
	}
	return nil, fmt.Errorf("运算符 %s 类型错误", op)
}

func rPred(x *lang.PredExpr, e *rEnv) (any, error) {
	switch x.Kind {
	case "IS NULL", "IS NOT NULL":
		v, err := rEval(x.X, e)
		if err != nil {
			return nil, err
		}
		if x.Kind == "IS NULL" {
			return v == nil, nil
		}
		return v != nil, nil
	case "LIKE", "NOT LIKE":
		v, err := rEval(x.X, e)
		if err != nil {
			return nil, err
		}
		p, err := rEval(x.Y, e)
		if err != nil {
			return nil, err
		}
		if v == nil || p == nil {
			return nil, nil
		}
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("LIKE 左值非文本")
		}
		pat, ok := p.(string)
		if !ok {
			return nil, fmt.Errorf("LIKE 模式非文本")
		}
		m := rLike(strings.ToLower(s), strings.ToLower(pat))
		if x.Kind == "NOT LIKE" {
			return !m, nil
		}
		return m, nil
	case "IN", "NOT IN":
		v, err := rEval(x.X, e)
		if err != nil {
			return nil, err
		}
		if v == nil {
			return nil, nil
		}
		hit := false
		for _, le := range x.List {
			lv, err := rEval(le, e)
			if err != nil {
				return nil, err
			}
			if lv == nil {
				continue
			}
			if c, err := rCmp(v, lv); err == nil && c == 0 {
				hit = true
				break
			}
		}
		if x.Kind == "NOT IN" {
			return !hit, nil
		}
		return hit, nil
	}
	return nil, fmt.Errorf("未知谓词")
}

func rLike(s, pat string) bool {
	rs := []rune(s)
	rp := []rune(pat)
	var walk func(i, j int) bool
	walk = func(i, j int) bool {
		for j < len(rp) {
			if rp[j] == '%' {
				for j < len(rp) && rp[j] == '%' {
					j++
				}
				if j == len(rp) {
					return true
				}
				for k := i; k <= len(rs); k++ {
					if walk(k, j) {
						return true
					}
				}
				return false
			}
			if i >= len(rs) {
				return false
			}
			if rp[j] != '_' && rp[j] != rs[i] {
				return false
			}
			i++
			j++
		}
		return i == len(rs)
	}
	return walk(0, 0)
}

func rCall(x *lang.CallExpr, e *rEnv) (any, error) {
	args := make([]any, 0, len(x.Args))
	for _, a := range x.Args {
		v, err := rEval(a, e)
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
		s, ok := args[0].(string)
		if !ok {
			return nil, fmt.Errorf("LENGTH 需要文本")
		}
		return int64(utf8.RuneCountInString(s)), nil
	case "UPPER":
		return strings.ToUpper(rStr(args[0])), nil
	case "LOWER":
		return strings.ToLower(rStr(args[0])), nil
	case "CONCAT":
		var b strings.Builder
		for _, v := range args {
			if v != nil {
				b.WriteString(model.FormatValue(v))
			}
		}
		return b.String(), nil
	case "ABS":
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
			return nil, fmt.Errorf("ABS 需要数字")
		}
	case "ROUND":
		f, ok := rFloat(args[0])
		if !ok {
			return nil, fmt.Errorf("ROUND 需要数字")
		}
		n := 0
		if len(args) == 2 && args[1] != nil {
			ni, ok := rInt(args[1])
			if !ok {
				return nil, fmt.Errorf("ROUND 位数需整数")
			}
			n = int(ni)
		}
		if n < 0 {
			n = 0
		}
		p := math.Pow10(n)
		return math.Round(f*p) / p, nil
	case "CURRENT_TIMESTAMP":
		// Reference runs only against generated deterministic workloads;
		// provide a fixed value so any comparison stays stable.
		return "1970-01-01 00:00:00", nil
	default:
		return nil, fmt.Errorf("未知函数 %s", x.Name)
	}
}

func rStr(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return model.FormatValue(v)
}
