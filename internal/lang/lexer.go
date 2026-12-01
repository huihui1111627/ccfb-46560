package lang

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

type tokKind int

const (
	tEOF tokKind = iota
	tIdent
	tInt
	tFloat
	tString
	tPunct
	tKeyword
)

type token struct {
	kind tokKind
	text string
	pos  int // byte offset of first char
	end  int // byte offset just after last char
}

type lexer struct {
	src  string
	pos  int
	toks []token
}

func lex(src string) ([]token, error) {
	l := &lexer{src: src}
	for l.pos < len(src) {
		ch := src[l.pos]
		switch {
		case ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r':
			l.pos++
		case strings.HasPrefix(src[l.pos:], "--"):
			l.skipLineComment()
		case strings.HasPrefix(src[l.pos:], "/*"):
			if err := l.skipBlockComment(); err != nil {
				return nil, err
			}
		case ch == '\'':
			if err := l.lexString('\''); err != nil {
				return nil, err
			}
		case ch == '"':
			if err := l.lexString('"'); err != nil {
				return nil, err
			}
		case ch >= '0' && ch <= '9':
			l.lexNumber()
		case isIdentStartAt(l.src, l.pos):
			l.lexIdent()
		default:
			l.lexPunct()
		}
	}
	l.toks = append(l.toks, token{kind: tEOF, text: "", pos: l.pos, end: l.pos})
	return l.toks, nil
}

func (l *lexer) skipLineComment() {
	l.pos += 2
	for l.pos < len(l.src) && l.src[l.pos] != '\n' {
		l.pos++
	}
}

func (l *lexer) skipBlockComment() error {
	start := l.pos
	l.pos += 2
	for l.pos < len(l.src) {
		if strings.HasPrefix(l.src[l.pos:], "*/") {
			l.pos += 2
			return nil
		}
		l.pos++
	}
	return fmt.Errorf("未闭合的块注释（起始偏移 %d）", start)
}

// lexString reads a quoted string. For single quotes, ” is an escaped quote.
// For double quotes (identifiers), "" is an escaped quote and the result is
// emitted as an identifier token.
func (l *lexer) lexString(quote byte) error {
	start := l.pos
	l.pos++ // opening quote
	var b strings.Builder
	for l.pos < len(l.src) {
		c := l.src[l.pos]
		if c == quote {
			if l.pos+1 < len(l.src) && l.src[l.pos+1] == quote {
				b.WriteByte(quote)
				l.pos += 2
				continue
			}
			l.pos++ // closing
			val := b.String()
			if quote == '"' {
				l.toks = append(l.toks, token{kind: tIdent, text: val, pos: start, end: l.pos})
			} else {
				l.toks = append(l.toks, token{kind: tString, text: val, pos: start, end: l.pos})
			}
			return nil
		}
		if c == '\\' && l.pos+1 < len(l.src) {
			// Common escapes for convenience.
			switch l.src[l.pos+1] {
			case 'n':
				b.WriteByte('\n')
			case 't':
				b.WriteByte('\t')
			case 'r':
				b.WriteByte('\r')
			case '\\':
				b.WriteByte('\\')
			case '\'':
				b.WriteByte('\'')
			default:
				b.WriteByte(c)
				b.WriteByte(l.src[l.pos+1])
			}
			l.pos += 2
			continue
		}
		r, size := utf8.DecodeRuneInString(l.src[l.pos:])
		b.WriteRune(r)
		l.pos += size
	}
	return fmt.Errorf("未闭合的字符串（起始偏移 %d）", start)
}

func (l *lexer) lexNumber() {
	start := l.pos
	isFloat := false
	for l.pos < len(l.src) && l.src[l.pos] >= '0' && l.src[l.pos] <= '9' {
		l.pos++
	}
	if l.pos < len(l.src) && l.src[l.pos] == '.' {
		// Only treat '.' as decimal point when followed by a digit (otherwise
		// it is the column/table qualifier dot).
		if l.pos+1 < len(l.src) && l.src[l.pos+1] >= '0' && l.src[l.pos+1] <= '9' {
			isFloat = true
			l.pos++
			for l.pos < len(l.src) && l.src[l.pos] >= '0' && l.src[l.pos] <= '9' {
				l.pos++
			}
		}
	}
	// exponent
	if l.pos < len(l.src) && (l.src[l.pos] == 'e' || l.src[l.pos] == 'E') {
		save := l.pos
		l.pos++
		if l.pos < len(l.src) && (l.src[l.pos] == '+' || l.src[l.pos] == '-') {
			l.pos++
		}
		if l.pos < len(l.src) && l.src[l.pos] >= '0' && l.src[l.pos] <= '9' {
			isFloat = true
			for l.pos < len(l.src) && l.src[l.pos] >= '0' && l.src[l.pos] <= '9' {
				l.pos++
			}
		} else {
			l.pos = save
		}
	}
	text := l.src[start:l.pos]
	if isFloat {
		l.toks = append(l.toks, token{kind: tFloat, text: text, pos: start, end: l.pos})
	} else {
		l.toks = append(l.toks, token{kind: tInt, text: text, pos: start, end: l.pos})
	}
}

func isIdentStartAt(src string, pos int) bool {
	r, _ := utf8.DecodeRuneInString(src[pos:])
	return r == '_' || (r != utf8.RuneError && unicode.IsLetter(r))
}

func isIdentPart(ch rune) bool {
	return ch == '_' || unicode.IsLetter(ch) || unicode.IsDigit(ch)
}

func (l *lexer) lexIdent() {
	start := l.pos
	for l.pos < len(l.src) {
		r, size := utf8.DecodeRuneInString(l.src[l.pos:])
		if isIdentPart(r) {
			l.pos += size
		} else {
			break
		}
	}
	text := l.src[start:l.pos]
	upper := strings.ToUpper(text)
	if keywords[upper] {
		l.toks = append(l.toks, token{kind: tKeyword, text: upper, pos: start, end: l.pos})
	} else {
		l.toks = append(l.toks, token{kind: tIdent, text: text, pos: start, end: l.pos})
	}
}

func (l *lexer) lexPunct() {
	start := l.pos
	ch := l.src[l.pos]
	two := ""
	if l.pos+1 < len(l.src) {
		two = l.src[l.pos : l.pos+2]
	}
	switch two {
	case "<=", ">=", "<>", "!=", "==", "||":
		l.pos += 2
		l.toks = append(l.toks, token{kind: tPunct, text: two, pos: start, end: l.pos})
		return
	}
	single := string(ch)
	l.pos++
	l.toks = append(l.toks, token{kind: tPunct, text: single, pos: start, end: l.pos})
}

var keywords = map[string]bool{
	"CREATE": true, "TABLE": true, "TRIGGER": true, "ORDER": true,
	"BEFORE": true, "AFTER": true, "STATEMENT": true, "ROW": true,
	"INSERT": true, "UPDATE": true, "DELETE": true, "TRUNCATE": true,
	"ON": true, "OF": true, "WHEN": true, "BEGIN": true, "END": true,
	"INTO": true, "VALUES": true, "SET": true, "FROM": true, "WHERE": true,
	"SELECT": true, "SIGNAL": true, "AND": true, "OR": true, "NOT": true,
	"NULL": true, "TRUE": true, "FALSE": true, "LIKE": true, "IN": true,
	"IS": true, "BY": true, "DISTINCT": true, "CURRENT_TIMESTAMP": true,
	"PRIORITY": true,
}
