-- =====================================================================
-- 虫草收购站 · 演示种子脚本
-- 收购单改动 -> 库存 / 货款 / 质检 / 溯源 / 操作日志 连锁反应
-- 本脚本同时被：网页首次启动（写入 WAL）、重置按钮、差分测试的
-- “手工中文场景双实现比对”使用。
-- =====================================================================

-- ---------- 表结构 ----------
CREATE TABLE 收购户 (
  户号 TEXT,
  姓名 TEXT,
  电话 TEXT,
  等级 TEXT
);

CREATE TABLE 收购单 (
  单号 TEXT,
  户号 TEXT,
  品类 TEXT,
  等级 TEXT,
  重量 REAL,
  单价 REAL,
  货款 REAL,
  状态 TEXT,
  日期 TEXT
);

CREATE TABLE 库存 (
  品类 TEXT,
  库存量 REAL,
  库存金额 REAL
);

CREATE TABLE 货款 (
  单号 TEXT,
  户号 TEXT,
  金额 REAL,
  状态 TEXT
);

CREATE TABLE 质检 (
  质检号 TEXT,
  单号 TEXT,
  等级 TEXT,
  合格率 REAL,
  检验员 TEXT
);

CREATE TABLE 溯源 (
  溯源码 TEXT,
  单号 TEXT,
  地块 TEXT,
  采收日期 TEXT
);

CREATE TABLE 操作日志 (
  动作 TEXT,
  详情 TEXT
);

-- 互踢循环演示表（两个触发器互相改对方的表，直到深度上限回滚）
CREATE TABLE 互踢甲 (id INT, n INT);
CREATE TABLE 互踢乙 (id INT, n INT);

-- ---------- 基础数据 ----------
INSERT INTO 收购户 (户号, 姓名, 电话, 等级) VALUES ('H001', '扎西', '13800000001', '特级');
INSERT INTO 收购户 (户号, 姓名, 电话, 等级) VALUES ('H002', '卓玛', '13800000002', '一级');
INSERT INTO 收购户 (户号, 姓名, 电话, 等级) VALUES ('H003', '多吉', '13800000003', '二级');

INSERT INTO 库存 (品类, 库存量, 库存金额) VALUES ('那曲虫草', 500.0, 1400000.0);
INSERT INTO 库存 (品类, 库存量, 库存金额) VALUES ('玉树虫草', 300.5, 661100.0);
INSERT INTO 库存 (品类, 库存量, 库存金额) VALUES ('果洛虫草', 200.0, 320000.0);

-- ---------- 触发器（顺序由 ORDER + 创建序号决定） ----------

-- T1 收购单插入后：加库存、生成货款/质检/溯源、写日志（一条插入引起 5 张表连锁）
CREATE TRIGGER trg_order_ins_after ORDER 10 AFTER ROW INSERT ON 收购单
BEGIN
  UPDATE 库存 SET 库存量 = 库存量 + NEW.重量, 库存金额 = 库存金额 + NEW.重量 * NEW.单价 WHERE 品类 = NEW.品类;
  INSERT INTO 货款 (单号, 户号, 金额, 状态) VALUES (NEW.单号, NEW.户号, NEW.重量 * NEW.单价, '待付');
  INSERT INTO 质检 (质检号, 单号, 等级, 合格率, 检验员) VALUES (CONCAT('QC-', NEW.单号), NEW.单号, NEW.等级, 0.95, '待检');
  INSERT INTO 溯源 (溯源码, 单号, 地块, 采收日期) VALUES (CONCAT('TR-', NEW.单号), NEW.单号, '那曲核心地块', NEW.日期);
  INSERT INTO 操作日志 (动作, 详情) VALUES ('收购单入库', CONCAT('新增收购单 ', NEW.单号, '，品类 ', NEW.品类, '，重量 ', NEW.重量, ' 克'));
END;

-- T2 收购单重量/单价改动后：按差值调整库存、同步货款表、回写收购单货款列
-- 注意 OF 只监听 重量,单价；它内部回写 货款 列不会再次触发自己（列过滤）
CREATE TRIGGER trg_order_price_upd ORDER 10 AFTER ROW UPDATE ON 收购单 OF 重量, 单价
BEGIN
  UPDATE 库存 SET 库存量 = 库存量 + (NEW.重量 - OLD.重量), 库存金额 = 库存金额 + (NEW.重量 * NEW.单价 - OLD.重量 * OLD.单价) WHERE 品类 = NEW.品类;
  UPDATE 货款 SET 金额 = NEW.重量 * NEW.单价 WHERE 单号 = NEW.单号;
  UPDATE 收购单 SET 货款 = NEW.重量 * NEW.单价 WHERE 单号 = NEW.单号;
  INSERT INTO 操作日志 (动作, 详情) VALUES ('改单调价', CONCAT('收购单 ', NEW.单号, ' 重量/单价变更：', OLD.重量, '/', OLD.单价, ' -> ', NEW.重量, '/', NEW.单价));
END;

-- T3 收购单货款列改动后：把货款同步到货款表（由 T2 的回写连锁触发）
CREATE TRIGGER trg_order_pay_col ORDER 20 AFTER ROW UPDATE ON 收购单 OF 货款
BEGIN
  UPDATE 货款 SET 金额 = NEW.货款 WHERE 单号 = NEW.单号;
  INSERT INTO 操作日志 (动作, 详情) VALUES ('货款列同步', CONCAT('收购单 ', NEW.单号, ' 货款列 = ', NEW.货款, '，已同步货款表'));
END;

-- T4 删除收购户前：级联删除其全部收购单（需求故事里“删户”的连锁起点）
CREATE TRIGGER trg_buyer_del_before ORDER 10 BEFORE ROW DELETE ON 收购户
BEGIN
  DELETE FROM 收购单 WHERE 户号 = OLD.户号;
  INSERT INTO 操作日志 (动作, 详情) VALUES ('删除收购户', CONCAT('删除收购户 ', OLD.户号, ' ', OLD.姓名, '，开始级联清理其单据'));
END;

-- T5 收购单删除后：级联删除货款/质检/溯源，并写日志
CREATE TRIGGER trg_order_del_cascade ORDER 10 AFTER ROW DELETE ON 收购单
BEGIN
  DELETE FROM 货款 WHERE 单号 = OLD.单号;
  DELETE FROM 质检 WHERE 单号 = OLD.单号;
  DELETE FROM 溯源 WHERE 单号 = OLD.单号;
  INSERT INTO 操作日志 (动作, 详情) VALUES ('收购单级联删除', CONCAT('单据 ', OLD.单号, ' 的货款/质检/溯源记录已连锁删除'));
END;

-- T6 质检语句删除后：用语句级过渡表 OLD_ROWS 把被删质检号记入日志（需求 4）
CREATE TRIGGER trg_qc_stmt_del_log ORDER 10 AFTER STATEMENT DELETE ON 质检
BEGIN
  INSERT INTO 操作日志 (动作, 详情) SELECT '质检删除留痕', CONCAT('语句级清理质检记录：', 质检号) FROM OLD_ROWS;
END;

-- T7 清空收购单【前】语句级触发器：OLD_ROWS 即全表，逐行留痕；TRUNCATE 不触发任何行级触发器
CREATE TRIGGER trg_order_trunc_before ORDER 10 BEFORE STATEMENT TRUNCATE ON 收购单
BEGIN
  INSERT INTO 操作日志 (动作, 详情) SELECT '清空收购单(前)', CONCAT('将清空单据 ', 单号, '（', 品类, '）') FROM OLD_ROWS;
END;

-- T8 清空收购单【后】语句级触发器：显式清空三张子表（它们的 DELETE 仍会触发各自语句级触发器）
CREATE TRIGGER trg_order_trunc_after ORDER 10 AFTER STATEMENT TRUNCATE ON 收购单
BEGIN
  DELETE FROM 货款;
  DELETE FROM 质检;
  DELETE FROM 溯源;
  INSERT INTO 操作日志 (动作, 详情) VALUES ('清空收购单(后)', '收购单已清空，货款/质检/溯源已连锁清空');
END;

-- T9 质检准入闸门：合格率低于 0.6 直接 SIGNAL，整条语句回滚并携带完整触发链（需求 6）
CREATE TRIGGER trg_qc_gate ORDER 10 BEFORE ROW INSERT ON 质检
WHEN NEW.合格率 < 0.6
BEGIN
  SIGNAL '质检合格率低于 0.6，禁止录入质检记录';
END;

-- T10/T11 互踢循环：两个触发器互相改对方的表，链深超过上限即在对应层失败并整体回滚（需求 3）
CREATE TRIGGER trg_kick_a ORDER 10 AFTER ROW UPDATE ON 互踢甲 OF n
BEGIN
  UPDATE 互踢乙 SET n = n + 1 WHERE id = 1;
END;

CREATE TRIGGER trg_kick_b ORDER 10 AFTER ROW UPDATE ON 互踢乙 OF n
BEGIN
  UPDATE 互踢甲 SET n = n + 1 WHERE id = 1;
END;

-- ---------- 业务数据（插入收购单会经 T1 自动生成货款/质检/溯源） ----------
INSERT INTO 收购单 (单号, 户号, 品类, 等级, 重量, 单价, 货款, 状态, 日期)
  VALUES ('SG-2026-001', 'H001', '那曲虫草', '特级', 100.0, 280.0, 28000.0, '已入库', '2026-11-20');
INSERT INTO 收购单 (单号, 户号, 品类, 等级, 重量, 单价, 货款, 状态, 日期)
  VALUES ('SG-2026-002', 'H002', '玉树虫草', '一级', 50.5, 220.0, 11110.0, '待质检', '2026-11-22');
INSERT INTO 收购单 (单号, 户号, 品类, 等级, 重量, 单价, 货款, 状态, 日期)
  VALUES ('SG-2026-003', 'H003', '果洛虫草', '二级', 80.0, 160.0, 12800.0, '已入库', '2026-11-25');

INSERT INTO 互踢甲 (id, n) VALUES (1, 0);
INSERT INTO 互踢乙 (id, n) VALUES (1, 0);
