// Package lang implements the small SQL-like statement language:
// lexer, recursive-descent parser and AST. It is shared by the engine and
// the independent reference implementation.
package lang

// Phase is one of the four trigger timing points.
type Phase string

const (
	PhaseBeforeStmt Phase = "BEFORE_STATEMENT"
	PhaseBeforeRow  Phase = "BEFORE_ROW"
	PhaseAfterRow   Phase = "AFTER_ROW"
	PhaseAfterStmt  Phase = "AFTER_STATEMENT"
)

func (p Phase) RowLevel() bool { return p == PhaseBeforeRow || p == PhaseAfterRow }

// Event is the triggering operation.
type Event string

const (
	EvInsert   Event = "INSERT"
	EvUpdate   Event = "UPDATE"
	EvDelete   Event = "DELETE"
	EvTruncate Event = "TRUNCATE"
)

// Stmt is implemented by all top-level statements and trigger body statements.
type Stmt interface{ stmtNode() }

type ColDef struct {
	Name string
	Type string // raw type spelling, normalized by model.NormalizeType
}

type CreateTableStmt struct {
	Name string
	Cols []ColDef
}

func (*CreateTableStmt) stmtNode() {}

// BodyStmt pairs a parsed trigger-body statement with its exact source text
// (used by the trace and the error chain).
type BodyStmt struct {
	Stmt Stmt
	Text string
}

type CreateTriggerStmt struct {
	Name     string
	Order    int
	Phase    Phase
	Event    Event
	Table    string
	Columns  []string // OF columns (UPDATE only)
	When     Expr     // optional row condition
	WhenText string   // exact source of When
	Body     []BodyStmt
}

func (*CreateTriggerStmt) stmtNode() {}

type Assign struct {
	Col  string
	Expr Expr
}

type InsertStmt struct {
	Table   string
	Columns []string // nil => all columns of the table in declared order
	Values  []Expr   // one VALUES tuple
	Select  *SelectStmt
}

func (*InsertStmt) stmtNode() {}

type UpdateStmt struct {
	Table   string
	Assigns []Assign
	Where   Expr // nil => all rows
}

func (*UpdateStmt) stmtNode() {}

type DeleteStmt struct {
	Table string
	Where Expr // nil => all rows
}

func (*DeleteStmt) stmtNode() {}

type TruncateStmt struct {
	Table string
}

func (*TruncateStmt) stmtNode() {}

type SignalStmt struct {
	Message string
}

func (*SignalStmt) stmtNode() {}

type SelectItem struct {
	Expr  Expr
	Alias string
}

type SelectStmt struct {
	Items []SelectItem
	From  string // real table or virtual relation name
	Where Expr
}

func (*SelectStmt) stmtNode() {}

// ---------- expressions ----------

type Expr interface{ exprNode() }

type LitKind int

const (
	LitInt LitKind = iota
	LitFloat
	LitString
	LitBool
	LitNull
)

type LitExpr struct {
	Kind  LitKind
	Int   int64
	Float float64
	Str   string
	Bool  bool
}

func (*LitExpr) exprNode() {}

// NameExpr is a possibly qualified column reference: Parts = ["col"]
// or ["new","col"] / ["old","col"] / ["table","col"].
type NameExpr struct {
	Parts []string
}

func (*NameExpr) exprNode() {}

type UnaryExpr struct {
	Op string // "-" | "+" | "NOT"
	X  Expr
}

func (*UnaryExpr) exprNode() {}

type BinaryExpr struct {
	Op string // + - * / % || = == != <> < <= > >= AND OR
	L  Expr
	R  Expr
}

func (*BinaryExpr) exprNode() {}

// PredExpr covers IN / LIKE / IS NULL style predicates that don't fit Binary.
type PredExpr struct {
	Kind string // "IN" | "NOT IN" | "LIKE" | "NOT LIKE" | "IS NULL" | "IS NOT NULL"
	X    Expr
	Y    Expr // LIKE pattern / IS target ignored
	List []Expr
}

func (*PredExpr) exprNode() {}

type CallExpr struct {
	Name string
	Args []Expr
}

func (*CallExpr) exprNode() {}
