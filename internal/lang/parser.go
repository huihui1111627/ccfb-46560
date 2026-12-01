package lang

import (
	"fmt"
	"strconv"
	"strings"
)

// ParsedStmt pairs an AST node with its exact source text.
type ParsedStmt struct {
	Stmt Stmt
	Text string
}

type parser struct {
	src     string
	toks    []token
	p       int
	lastEnd int
}

// ParseScript parses a whole script (multiple top-level statements).
// Semicolons inside CREATE TRIGGER ... BEGIN ... END are consumed as part
// of the trigger body.
func ParseScript(src string) ([]ParsedStmt, error) {
	toks, err := lex(src)
	if err != nil {
		return nil, err
	}
	p := &parser{src: src, toks: toks}
	var out []ParsedStmt
	for !p.at(tEOF) {
		if p.consumePunct(";") {
			continue
		}
		ps, err := p.parseStmt()
		if err != nil {
			return nil, err
		}
		out = append(out, ps)
		p.consumePunct(";")
	}
	return out, nil
}

func (p *parser) cur() token { return p.toks[p.p] }

func (p *parser) at(k tokKind) bool { return p.cur().kind == k }

func (p *parser) atPunct(s string) bool {
	t := p.cur()
	return t.kind == tPunct && t.text == s
}

func (p *parser) atKeyword(s string) bool {
	t := p.cur()
	return t.kind == tKeyword && t.text == strings.ToUpper(s)
}

func (p *parser) next() token {
	t := p.cur()
	if p.p < len(p.toks)-1 {
		p.p++
	}
	p.lastEnd = t.end
	return t
}

func (p *parser) consumePunct(s string) bool {
	if p.atPunct(s) {
		p.next()
		return true
	}
	return false
}

func (p *parser) expectPunct(s string) error {
	if !p.atPunct(s) {
		return p.errorf("期望 %q，实际得到 %s", s, p.cur().text)
	}
	p.next()
	return nil
}

func (p *parser) consumeKeyword(s string) bool {
	if p.atKeyword(s) {
		p.next()
		return true
	}
	return false
}

func (p *parser) expectKeyword(s string) error {
	if !p.atKeyword(s) {
		return p.errorf("期望关键字 %s，实际得到 %s", strings.ToUpper(s), p.tokDesc())
	}
	p.next()
	return nil
}

func (p *parser) tokDesc() string {
	t := p.cur()
	if t.kind == tEOF {
		return "EOF"
	}
	return fmt.Sprintf("%q", t.text)
}

func (p *parser) errorf(format string, args ...any) error {
	t := p.cur()
	return fmt.Errorf("语法错误(偏移 %d, 附近 %q): %s", t.pos, truncate(t.text, 40), fmt.Sprintf(format, args...))
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// expectName reads an identifier (also accepts a keyword-like bare word).
func (p *parser) expectName() (string, error) {
	t := p.cur()
	if t.kind == tIdent || t.kind == tKeyword {
		p.next()
		return t.text, nil
	}
	return "", p.errorf("期望标识符，实际得到 %s", p.tokDesc())
}

func (p *parser) parseNameParts() ([]string, error) {
	first, err := p.expectName()
	if err != nil {
		return nil, err
	}
	parts := []string{first}
	for p.atPunct(".") {
		save := p.p
		p.next()
		seg, err := p.expectName()
		if err != nil {
			p.p = save
			break
		}
		parts = append(parts, seg)
	}
	return parts, nil
}

func (p *parser) parseStmt() (ParsedStmt, error) {
	start := p.cur().pos
	var st Stmt
	var err error
	t := p.cur()
	switch {
	case p.atKeyword("CREATE"):
		st, err = p.parseCreate()
	case p.atKeyword("INSERT"):
		st, err = p.parseInsert()
	case p.atKeyword("UPDATE"):
		st, err = p.parseUpdate()
	case p.atKeyword("DELETE"):
		st, err = p.parseDelete()
	case p.atKeyword("TRUNCATE"):
		st, err = p.parseTruncate()
	case p.atKeyword("SELECT"):
		st, err = p.parseSelect()
	case p.atKeyword("SIGNAL"):
		st, err = p.parseSignal()
	default:
		return ParsedStmt{}, p.errorf("无法识别的语句开头 %s", p.tokDesc())
	}
	if err != nil {
		return ParsedStmt{}, err
	}
	end := p.lastEnd
	if end < start {
		end = start
	}
	_ = t
	return ParsedStmt{Stmt: st, Text: strings.TrimSpace(p.src[start:end])}, nil
}

// ---------------- CREATE ----------------

func (p *parser) parseCreate() (Stmt, error) {
	if err := p.expectKeyword("CREATE"); err != nil {
		return nil, err
	}
	if p.atKeyword("TABLE") {
		return p.parseCreateTable()
	}
	if p.atKeyword("TRIGGER") {
		return p.parseCreateTrigger()
	}
	return nil, p.errorf("CREATE 后只支持 TABLE / TRIGGER")
}

func (p *parser) parseCreateTable() (Stmt, error) {
	if err := p.expectKeyword("TABLE"); err != nil {
		return nil, err
	}
	name, err := p.expectName()
	if err != nil {
		return nil, err
	}
	if err := p.expectPunct("("); err != nil {
		return nil, err
	}
	var cols []ColDef
	for !p.atPunct(")") {
		cn, err := p.expectName()
		if err != nil {
			return nil, err
		}
		ty, err := p.parseType()
		if err != nil {
			return nil, err
		}
		cols = append(cols, ColDef{Name: cn, Type: ty})
		if p.consumePunct(",") {
			continue
		}
		break
	}
	if err := p.expectPunct(")"); err != nil {
		return nil, err
	}
	return &CreateTableStmt{Name: name, Cols: cols}, nil
}

// parseType reads a type name with optional (size) and "PRECISION" tail.
func (p *parser) parseType() (string, error) {
	t := p.cur()
	if t.kind != tIdent && t.kind != tKeyword {
		return "", p.errorf("期望列类型，实际得到 %s", p.tokDesc())
	}
	parts := []string{t.text}
	p.next()
	if p.atPunct("(") {
		p.next()
		for !p.atPunct(")") && !p.at(tEOF) {
			p.next()
		}
		if err := p.expectPunct(")"); err != nil {
			return "", err
		}
	}
	if p.atKeyword("PRECISION") {
		parts = append(parts, p.cur().text)
		p.next()
	}
	return strings.Join(parts, " "), nil
}

func (p *parser) parseCreateTrigger() (Stmt, error) {
	if err := p.expectKeyword("TRIGGER"); err != nil {
		return nil, err
	}
	name, err := p.expectName()
	if err != nil {
		return nil, err
	}
	order := 100
	if p.consumeKeyword("ORDER") {
		t := p.cur()
		if t.kind != tInt {
			return nil, p.errorf("ORDER 后需要整数顺序值")
		}
		n, err := strconv.Atoi(t.text)
		if err != nil {
			return nil, err
		}
		order = n
		p.next()
	}
	// phase: BEFORE/AFTER + STATEMENT/ROW
	var phase Phase
	switch {
	case p.consumeKeyword("BEFORE"):
		if p.consumeKeyword("STATEMENT") {
			phase = PhaseBeforeStmt
		} else if p.consumeKeyword("ROW") {
			phase = PhaseBeforeRow
		} else {
			return nil, p.errorf("BEFORE 后需要 STATEMENT 或 ROW")
		}
	case p.consumeKeyword("AFTER"):
		if p.consumeKeyword("STATEMENT") {
			phase = PhaseAfterStmt
		} else if p.consumeKeyword("ROW") {
			phase = PhaseAfterRow
		} else {
			return nil, p.errorf("AFTER 后需要 STATEMENT 或 ROW")
		}
	default:
		return nil, p.errorf("触发器需要 BEFORE/AFTER 时机")
	}
	// event
	var ev Event
	switch {
	case p.consumeKeyword("INSERT"):
		ev = EvInsert
	case p.consumeKeyword("UPDATE"):
		ev = EvUpdate
	case p.consumeKeyword("DELETE"):
		ev = EvDelete
	case p.consumeKeyword("TRUNCATE"):
		ev = EvTruncate
	default:
		return nil, p.errorf("需要事件 INSERT/UPDATE/DELETE/TRUNCATE，实际 %s", p.tokDesc())
	}
	if err := p.expectKeyword("ON"); err != nil {
		return nil, err
	}
	table, err := p.expectName()
	if err != nil {
		return nil, err
	}
	var cols []string
	if p.consumeKeyword("OF") {
		if p.consumePunct("(") {
			for !p.atPunct(")") {
				c, err := p.expectName()
				if err != nil {
					return nil, err
				}
				cols = append(cols, c)
				if !p.consumePunct(",") {
					break
				}
			}
			if err := p.expectPunct(")"); err != nil {
				return nil, err
			}
		} else {
			for {
				c, err := p.expectName()
				if err != nil {
					return nil, err
				}
				cols = append(cols, c)
				if !p.consumePunct(",") {
					break
				}
			}
		}
	}
	var when Expr
	var whenText string
	if p.consumeKeyword("WHEN") {
		wStart := p.cur().pos
		when, err = p.parseExpr()
		if err != nil {
			return nil, err
		}
		whenText = strings.TrimSpace(p.src[wStart:p.lastEnd])
	}
	body, err := p.parseTriggerBody()
	if err != nil {
		return nil, err
	}
	return &CreateTriggerStmt{
		Name: name, Order: order, Phase: phase, Event: ev,
		Table: table, Columns: cols, When: when, WhenText: whenText, Body: body,
	}, nil
}

func (p *parser) parseTriggerBody() ([]BodyStmt, error) {
	if err := p.expectKeyword("BEGIN"); err != nil {
		return nil, p.errorf("触发器体需要 BEGIN")
	}
	var body []BodyStmt
	for {
		if p.atKeyword("END") {
			p.next()
			return body, nil
		}
		if p.at(tEOF) {
			return nil, p.errorf("触发器体缺少 END")
		}
		if p.consumePunct(";") {
			continue
		}
		ps, err := p.parseStmt()
		if err != nil {
			return nil, err
		}
		body = append(body, BodyStmt{Stmt: ps.Stmt, Text: ps.Text})
		p.consumePunct(";")
	}
}

// ---------------- DML ----------------

func (p *parser) parseInsert() (Stmt, error) {
	if err := p.expectKeyword("INSERT"); err != nil {
		return nil, err
	}
	if err := p.expectKeyword("INTO"); err != nil {
		return nil, err
	}
	table, err := p.expectName()
	if err != nil {
		return nil, err
	}
	var cols []string
	if p.atPunct("(") {
		p.next()
		for !p.atPunct(")") {
			c, err := p.expectName()
			if err != nil {
				return nil, err
			}
			cols = append(cols, c)
			if !p.consumePunct(",") {
				break
			}
		}
		if err := p.expectPunct(")"); err != nil {
			return nil, err
		}
	}
	if p.atKeyword("SELECT") {
		sel, err := p.parseSelect()
		if err != nil {
			return nil, err
		}
		return &InsertStmt{Table: table, Columns: cols, Select: sel}, nil
	}
	if err := p.expectKeyword("VALUES"); err != nil {
		return nil, err
	}
	if err := p.expectPunct("("); err != nil {
		return nil, err
	}
	var vals []Expr
	for !p.atPunct(")") {
		e, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		vals = append(vals, e)
		if !p.consumePunct(",") {
			break
		}
	}
	if err := p.expectPunct(")"); err != nil {
		return nil, err
	}
	return &InsertStmt{Table: table, Columns: cols, Values: vals}, nil
}

func (p *parser) parseUpdate() (Stmt, error) {
	if err := p.expectKeyword("UPDATE"); err != nil {
		return nil, err
	}
	table, err := p.expectName()
	if err != nil {
		return nil, err
	}
	if err := p.expectKeyword("SET"); err != nil {
		return nil, err
	}
	var assigns []Assign
	for {
		cn, err := p.expectName()
		if err != nil {
			return nil, err
		}
		if !p.atPunct("=") && !p.atPunct("==") {
			return nil, p.errorf("SET 后需要 = 赋值")
		}
		p.next()
		e, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		assigns = append(assigns, Assign{Col: cn, Expr: e})
		if !p.consumePunct(",") {
			break
		}
	}
	var where Expr
	if p.consumeKeyword("WHERE") {
		where, err = p.parseExpr()
		if err != nil {
			return nil, err
		}
	}
	return &UpdateStmt{Table: table, Assigns: assigns, Where: where}, nil
}

func (p *parser) parseDelete() (Stmt, error) {
	if err := p.expectKeyword("DELETE"); err != nil {
		return nil, err
	}
	if err := p.expectKeyword("FROM"); err != nil {
		return nil, err
	}
	table, err := p.expectName()
	if err != nil {
		return nil, err
	}
	var where Expr
	if p.consumeKeyword("WHERE") {
		where, err = p.parseExpr()
		if err != nil {
			return nil, err
		}
	}
	return &DeleteStmt{Table: table, Where: where}, nil
}

func (p *parser) parseTruncate() (Stmt, error) {
	if err := p.expectKeyword("TRUNCATE"); err != nil {
		return nil, err
	}
	p.consumeKeyword("TABLE")
	table, err := p.expectName()
	if err != nil {
		return nil, err
	}
	return &TruncateStmt{Table: table}, nil
}

func (p *parser) parseSignal() (Stmt, error) {
	if err := p.expectKeyword("SIGNAL"); err != nil {
		return nil, err
	}
	t := p.cur()
	if t.kind != tString {
		return nil, p.errorf("SIGNAL 后需要字符串消息")
	}
	p.next()
	return &SignalStmt{Message: t.text}, nil
}

func (p *parser) parseSelect() (*SelectStmt, error) {
	if err := p.expectKeyword("SELECT"); err != nil {
		return nil, err
	}
	var items []SelectItem
	for {
		if p.atPunct("*") {
			p.next()
			items = append(items, SelectItem{Alias: "*"})
		} else {
			e, err := p.parseExpr()
			if err != nil {
				return nil, err
			}
			alias := ""
			if p.consumeKeyword("AS") {
				a, err := p.expectName()
				if err != nil {
					return nil, err
				}
				alias = a
			}
			items = append(items, SelectItem{Expr: e, Alias: alias})
		}
		if !p.consumePunct(",") {
			break
		}
	}
	if err := p.expectKeyword("FROM"); err != nil {
		return nil, err
	}
	from, err := p.expectName()
	if err != nil {
		return nil, err
	}
	var where Expr
	if p.consumeKeyword("WHERE") {
		where, err = p.parseExpr()
		if err != nil {
			return nil, err
		}
	}
	return &SelectStmt{Items: items, From: from, Where: where}, nil
}

// ---------------- expressions ----------------

func (p *parser) parseExpr() (Expr, error) { return p.parseOr() }

func (p *parser) parseOr() (Expr, error) {
	l, err := p.parseAnd()
	if err != nil {
		return nil, err
	}
	for p.atKeyword("OR") {
		p.next()
		r, err := p.parseAnd()
		if err != nil {
			return nil, err
		}
		l = &BinaryExpr{Op: "OR", L: l, R: r}
	}
	return l, nil
}

func (p *parser) parseAnd() (Expr, error) {
	l, err := p.parseNot()
	if err != nil {
		return nil, err
	}
	for p.atKeyword("AND") {
		p.next()
		r, err := p.parseNot()
		if err != nil {
			return nil, err
		}
		l = &BinaryExpr{Op: "AND", L: l, R: r}
	}
	return l, nil
}

func (p *parser) parseNot() (Expr, error) {
	if p.atKeyword("NOT") {
		p.next()
		x, err := p.parseNot()
		if err != nil {
			return nil, err
		}
		return &UnaryExpr{Op: "NOT", X: x}, nil
	}
	return p.parseCmp()
}

func (p *parser) parseCmp() (Expr, error) {
	l, err := p.parseAdd()
	if err != nil {
		return nil, err
	}
	for {
		t := p.cur()
		switch {
		case t.kind == tPunct && isCmpOp(t.text):
			op := normalizeCmp(t.text)
			p.next()
			r, err := p.parseAdd()
			if err != nil {
				return nil, err
			}
			l = &BinaryExpr{Op: op, L: l, R: r}
		case p.atKeyword("LIKE"):
			p.next()
			y, err := p.parseAdd()
			if err != nil {
				return nil, err
			}
			l = &PredExpr{Kind: "LIKE", X: l, Y: y}
		case p.atKeyword("NOT") && p.lookaheadIs("LIKE"):
			p.next()
			p.next() // LIKE
			y, err := p.parseAdd()
			if err != nil {
				return nil, err
			}
			l = &PredExpr{Kind: "NOT LIKE", X: l, Y: y}
		case p.atKeyword("NOT") && p.lookaheadIs("IN"):
			p.next()
			p.next() // IN
			list, err := p.parseInList()
			if err != nil {
				return nil, err
			}
			l = &PredExpr{Kind: "NOT IN", X: l, List: list}
		case p.atKeyword("IN"):
			p.next()
			list, err := p.parseInList()
			if err != nil {
				return nil, err
			}
			l = &PredExpr{Kind: "IN", X: l, List: list}
		case p.atKeyword("IS"):
			p.next()
			neg := p.consumeKeyword("NOT")
			if err := p.expectKeyword("NULL"); err != nil {
				return nil, err
			}
			if neg {
				l = &PredExpr{Kind: "IS NOT NULL", X: l}
			} else {
				l = &PredExpr{Kind: "IS NULL", X: l}
			}
		default:
			return l, nil
		}
	}
}

func (p *parser) lookaheadIs(kw string) bool {
	if p.p+1 >= len(p.toks) {
		return false
	}
	t := p.toks[p.p+1]
	return t.kind == tKeyword && t.text == strings.ToUpper(kw)
}

func (p *parser) parseInList() ([]Expr, error) {
	if err := p.expectPunct("("); err != nil {
		return nil, err
	}
	var list []Expr
	for !p.atPunct(")") {
		e, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		list = append(list, e)
		if !p.consumePunct(",") {
			break
		}
	}
	if err := p.expectPunct(")"); err != nil {
		return nil, err
	}
	return list, nil
}

func isCmpOp(s string) bool {
	switch s {
	case "=", "==", "<>", "!=", "<", "<=", ">", ">=":
		return true
	}
	return false
}

func normalizeCmp(s string) string {
	switch s {
	case "==":
		return "="
	case "!=":
		return "<>"
	default:
		return s
	}
}

func (p *parser) parseAdd() (Expr, error) {
	l, err := p.parseMul()
	if err != nil {
		return nil, err
	}
	for {
		t := p.cur()
		if t.kind == tPunct && (t.text == "+" || t.text == "-" || t.text == "||") {
			op := t.text
			p.next()
			r, err := p.parseMul()
			if err != nil {
				return nil, err
			}
			l = &BinaryExpr{Op: op, L: l, R: r}
		} else {
			return l, nil
		}
	}
}

func (p *parser) parseMul() (Expr, error) {
	l, err := p.parseUnary()
	if err != nil {
		return nil, err
	}
	for {
		t := p.cur()
		if t.kind == tPunct && (t.text == "*" || t.text == "/" || t.text == "%") {
			op := t.text
			p.next()
			r, err := p.parseUnary()
			if err != nil {
				return nil, err
			}
			l = &BinaryExpr{Op: op, L: l, R: r}
		} else {
			return l, nil
		}
	}
}

func (p *parser) parseUnary() (Expr, error) {
	t := p.cur()
	if t.kind == tPunct && (t.text == "-" || t.text == "+") {
		op := t.text
		p.next()
		x, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		return &UnaryExpr{Op: op, X: x}, nil
	}
	return p.parsePrimary()
}

func (p *parser) parsePrimary() (Expr, error) {
	t := p.cur()
	switch t.kind {
	case tInt:
		p.next()
		n, err := strconv.ParseInt(t.text, 10, 64)
		if err != nil {
			return nil, p.errorf("整数字面量非法 %q", t.text)
		}
		return &LitExpr{Kind: LitInt, Int: n}, nil
	case tFloat:
		p.next()
		f, err := strconv.ParseFloat(t.text, 64)
		if err != nil {
			return nil, p.errorf("浮点字面量非法 %q", t.text)
		}
		return &LitExpr{Kind: LitFloat, Float: f}, nil
	case tString:
		p.next()
		return &LitExpr{Kind: LitString, Str: t.text}, nil
	case tKeyword:
		switch t.text {
		case "NULL":
			p.next()
			return &LitExpr{Kind: LitNull}, nil
		case "TRUE":
			p.next()
			return &LitExpr{Kind: LitBool, Bool: true}, nil
		case "FALSE":
			p.next()
			return &LitExpr{Kind: LitBool, Bool: false}, nil
		case "CURRENT_TIMESTAMP":
			p.next()
			return &CallExpr{Name: "CURRENT_TIMESTAMP"}, nil
		}
	}
	if p.atPunct("(") {
		p.next()
		e, err := p.parseExpr()
		if err != nil {
			return nil, err
		}
		if err := p.expectPunct(")"); err != nil {
			return nil, err
		}
		return e, nil
	}
	if t.kind == tIdent {
		parts, err := p.parseNameParts()
		if err != nil {
			return nil, err
		}
		// function call?
		if p.atPunct("(") && len(parts) == 1 {
			p.next()
			var args []Expr
			if !p.atPunct(")") {
				for {
					a, err := p.parseExpr()
					if err != nil {
						return nil, err
					}
					args = append(args, a)
					if !p.consumePunct(",") {
						break
					}
				}
			}
			if err := p.expectPunct(")"); err != nil {
				return nil, err
			}
			return &CallExpr{Name: strings.ToUpper(parts[0]), Args: args}, nil
		}
		return &NameExpr{Parts: parts}, nil
	}
	return nil, p.errorf("期望表达式，实际得到 %s", p.tokDesc())
}
