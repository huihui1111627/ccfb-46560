package lang

import (
	"testing"
)

func TestParseSmoke(t *testing.T) {
	sql := `
CREATE TABLE 收购单 (单号 TEXT, 重量 REAL, 单价 REAL, 状态 TEXT);
CREATE TRIGGER trg_demo ORDER 5 AFTER ROW UPDATE ON 收购单 OF 重量, 单价
WHEN NEW.重量 > 0
BEGIN
  UPDATE 库存 SET 库存量 = 库存量 + (NEW.重量 - OLD.重量) WHERE 品类 = NEW.品类;
  INSERT INTO 操作日志 (动作, 详情) VALUES ('改单', NEW.单号);
  SIGNAL 'boom';
END;
UPDATE 收购单 SET 单价 = 12.5, 重量 = c + 1 WHERE 单号 = 'SG-1';
DELETE FROM 收购户 WHERE 户号 = 'H1';
TRUNCATE TABLE 收购单;
INSERT INTO 日志 SELECT 'x', c0 FROM BEFORE WHERE c0 > 1 OR c1 LIKE 'a%';
`
	ps, err := ParseScript(sql)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(ps) != 6 {
		t.Fatalf("expected 6 top-level stmts, got %d: %+v", len(ps), ps)
	}
	trg, ok := ps[1].Stmt.(*CreateTriggerStmt)
	if !ok {
		t.Fatalf("second stmt not trigger: %T", ps[1].Stmt)
	}
	if trg.Phase != PhaseAfterRow || trg.Event != EvUpdate || trg.Order != 5 {
		t.Fatalf("bad trigger header: %+v", trg)
	}
	if len(trg.Columns) != 2 || len(trg.Body) != 3 {
		t.Fatalf("bad cols/body: %d cols %d body", len(trg.Columns), len(trg.Body))
	}
	if _, ok := trg.Body[0].Stmt.(*UpdateStmt); !ok {
		t.Fatalf("body[0] not update: %T", trg.Body[0].Stmt)
	}
	if trg.Body[0].Text == "" {
		t.Fatal("body text empty")
	}
}
