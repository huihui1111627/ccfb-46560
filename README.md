# 虫草收购站 · 触发器连锁执行层（Go）

一个用 Go 标准库写的小型关系数据库执行层：支持建表、四类时机的触发器和增删改/清空，
数据驻留内存 + JSONL 持久化日志（WAL），触发器逻辑用一套简单的 SQL -like 语句描述；
附带一个中文网页控制台，执行一条语句即可看到**整条连锁反应**——每一步是哪个触发器
引起的、改了哪些行（OLD→NEW diff）、最终提交还是回滚、错在哪一层/哪一行。

配套一个**固定种子差分自测**：随机生成几百套表结构与触发器、几千条语句，
由另写的、一步一步严格按 `SPEC.md` 规则推演的参照实现 `internal/ref` 并行执行，
每条语句后比对两边**所有表的内容、成败、深度/预算溢出标志**，完全一致才算通过。

## 快速开始

```bash
# 启动网页控制台（默认 http://127.0.0.1:8090，数据在 ./data/wal.log）
go run ./cmd/server

# 固定种子差分自测（默认 300 套 × 14 条工作负载，约 1.1 万条语句逐条比对）
go run ./cmd/difftest

# 可选参数
go run ./cmd/difftest --seed=20261202 --setups=300 --workload=16
go test ./...          # go test 内置 40 套精简差分 + 解析冒烟
```

网页打开后左侧有 8 个演示场景（新单五表连锁、改价差值连锁、同值列过滤、删户级联、
TRUNCATE、质检错误链、互踢循环深度溢出、SELECT）。首次启动自动载入“虫草收购站”
演示种子（9 张表、11 个触发器、3 张收购单及其连锁数据）；右上角可改嵌套深度上限、
切换“同值修改算不算改动”，“重置演示数据”会删除 WAL 并重新种子。

## 需求对照

| # | 需求 | 实现位置 / 体现 |
|---|---|---|
| 1 | 同表同操作多触发器顺序明确，四个时机分开 | `engine/exec.go` 固定阶段 `BEFORE_STATEMENT → BEFORE_ROW → 落行 → AFTER_ROW → AFTER_STATEMENT`；同 `(表,事件,时机)` 按 `(ORDER 升序, 创建 ID 升序)`；轨迹中跳过的触发器也留原因 |
| 2 | “语句开始前整表快照”与“到目前为止的实时表”分开 | 每帧深拷贝目标表快照；触发器上下文提供只读视图 `BEFORE/BEFORE_TABLE/OLD_TABLE`（开始快照）与 `CURRENT/CURRENT_TABLE/NOW_TABLE`（实时），另有过渡表 `OLD_ROWS/NEW_ROWS` |
| 3 | 嵌套深度上限，超限整条失败全撤销，网页显示层级 | 语句帧深度从 1 计；`MaxDepth` 超限在 `MaxDepth+1` 层抛 `DepthExceeded`，顶层快照回滚；轨迹含 L1…Lk 帧，错误链末尾 `depth` 链接标明溢出层（场景⑦设上限 6，在第 7 层 `trg_kick_b` 溢出） |
| 4 | 行级见 OLD/NEW，语句级见全部受影响行 | 行触发器绑定 `OLD.<列>`/`NEW.<列>` 与单行 diff；语句级触发器绑定 `OLD_ROWS`/`NEW_ROWS`（按处理顺序的全部行；TRUNCATE 时为全表），演示 T6/T7 用 `INSERT ... SELECT ... FROM OLD_ROWS` 留痕 |
| 5 | 只在指定列改动时触发；同值是否算改可配置 | `OF 列,...` 过滤；`Config.SameValueChange`（网页复选框 / API）决定 `SET c=c` 这类同值赋值是否计入变更列；默认值相等（`1` 与 `1.0` 视为相等）不算变更 |
| 6 | 错误信息带完整触发链 | `model.ChainError.Chain` 逐跳记录：用户语句 / 触发器（名、时机、事件、表、ORDER、行 rid 与行值）/ 触发器内语句 / 行 / 深度或预算；网页红色链路卡逐层展示 |
| 7 | 清空整表的触发器；不逐行触发行级，语句级要执行 | `TRUNCATE` 只触发 `BEFORE/AFTER STATEMENT TRUNCATE`；被清行作为 OLD 过渡集；演示 T7/T8 |
| 自测 | 固定种子几百套 + 几千条 + 独立参照 + 逐条比对 | `internal/difftest`（生成器 + harness）、`internal/ref`（独立求值器/执行器）、`cmd/difftest`、`internal/difftest/difftest_test.go` |

## 语言速览

```sql
CREATE TABLE 收购单 (单号 TEXT, 重量 REAL, 单价 REAL, 货款 REAL, 状态 TEXT);

CREATE TRIGGER trg_order_price_upd ORDER 10
  AFTER ROW UPDATE ON 收购单 OF 重量, 单价
  WHEN NEW.重量 > 0
BEGIN
  UPDATE 库存
     SET 库存量 = 库存量 + (NEW.重量 - OLD.重量),
         库存金额 = 库存金额 + (NEW.重量 * NEW.单价 - OLD.重量 * OLD.单价)
   WHERE 品类 = NEW.品类;
  UPDATE 货款 SET 金额 = NEW.重量 * NEW.单价 WHERE 单号 = NEW.单号;
  INSERT INTO 操作日志 (动作, 详情) VALUES ('改单', CONCAT('单号 ', NEW.单号));
END;

INSERT INTO 收购单 (...) VALUES (...);
UPDATE 收购单 SET 重量 = 重量 + 5 WHERE 单号 = 'SG-2026-001';
DELETE FROM 收购户 WHERE 户号 = 'H003';
TRUNCATE TABLE 收购单;
SELECT 单号, 重量 FROM 收购单 WHERE 重量 > 50;
SIGNAL '质检合格率过低';   -- 仅触发器体内
```

- 表达式：`+ - * / % ||`、比较（`= == != <> < <= > >=`）、`AND/OR/NOT`、`LIKE`、`IN`、
  `IS [NOT] NULL`、括号；函数 `COALESCE/LENGTH/UPPER/LOWER/CONCAT/ABS/ROUND`。
- 值类型 `INT/REAL/TEXT/BOOL/NULL`；`/` 恒为浮点且除零报错；标识符大小写不敏感，支持中文。
- 触发器体内允许 `INSERT/UPDATE/DELETE/TRUNCATE/INSERT...SELECT/SIGNAL`；
  特殊关系名 `BEFORE/CURRENT/OLD_ROWS/NEW_ROWS` 等见 `SPEC.md` 第 3 节。

完整、无歧义的执行规则（阶段顺序、候选行集合、快照语义、深度/预算计数、回滚与 WAL）
写在 [`SPEC.md`](SPEC.md)，引擎与参照实现都以它为契约。

## 架构与目录

```
cmd/server         网页服务入口（WAL 重放 / 首次种子 / HTTP）
cmd/difftest       固定种子差分自测命令
internal/lang      词法 + 递归下降解析 + AST（引擎与参照共享同一语言契约）
internal/model     值类型/规范化比较/类型 coercion/Config/ChainError/SPEC 原语
internal/engine    生产执行层：DB、事务快照回滚、四阶段帧执行、触发器、轨迹 Trace、
                   表达式求值、State DTO
internal/ref       独立参照实现：自带求值器与朴素逐步执行循环（不共享引擎执行代码）
internal/difftest  固定种子生成器（几百套表/触发器 + 几千条语句）与双实现比对 harness
internal/wal       JSONL 追加日志（每条已提交顶层语句一行，fsync）
internal/demo      内嵌虫草收购站演示脚本 seed.sql（网页种子 + 差分中文场景）
internal/web       net/http API + go:embed 的单页前端（index.html/style.css/app.js）
SPEC.md            语义规则契约
```

### 事务与持久化

每个顶层语句执行前对全库做深拷贝快照；成功才提交并向 WAL 追加该语句原文
（JSON Lines，JSON 转义换行，每条 `Sync`）；任何错误（含深度/预算溢出、`SIGNAL`、
运行时错误）都恢复快照、不写 WAL，结果 `rolled_back` 且保留完整轨迹。
重启时按 WAL 顺序重放（重放不再追加），触发器确定性地重新触发，重建内存库。
“重置演示数据”关闭并删除 WAL、清空内存库后重新执行内嵌种子。

### HTTP API

- `GET  /api/state` 全库表结构/行/触发器/配置
- `POST /api/script` `{sql, config?}` → `{results:[Result...], state}`（一条或多条语句，
  每条独立事务；`Result` 含 `ok/outcome/trace/error/affected/columns/rows`）
- `POST /api/config` `{config}` 更新 `maxDepth/sameValueChange/maxWork`
- `POST /api/reset` 重建 WAL 并重新种子
- `GET  /api/wal` 查看持久化记录

## 自测结果（本机 Go 1.26，darwin/arm64）

- `go run ./cmd/difftest`（固定种子 `20261202`，默认 300 套、每套 14 条工作负载）：
  **300 套 / 10,524 条语句逐条比对全部一致，进程退出码 0**；其中提交 3,271、回滚 929
  （深度溢出 516、工作量预算 5）；末尾内嵌虫草演示脚本也经双实现逐语句比对通过。
  生成器另含每集约 2–5 张表、每表 2–5 列、4–10 个触发器与种子行，故实际覆盖的
  建表/种子插入/触发器 DDL 与增删改语句总量过万，其中增删改类约 8 千条。
- 加压轮 `--setups=300 --workload=16`：11,124 条全部一致（回滚 1,068，深度溢出 598）；
  换种子 `--seed=99887766 --setups=200 --workload=18`：7,679 条全部一致。
- `go test ./...` 通过（含 40 套差分 `TestDifferentialFixedSeed` 与解析冒烟）；
  `gofmt -l` 无输出、`go vet ./...` 干净。
- 网页经 Playwright 无头浏览器实测 8 个场景点击、轨迹/diff/错误链/表/触发器/WAL
  渲染均正常，浏览器控制台零错误（截图核验过插入连锁与第 7 层深度溢出链路）。
- 持久化另测：服务器写入 31 条种子后重启，WAL 重放 31 条重建的状态与重启前
  规范化比对完全一致；“重置演示数据”可删日志、清库并重新种子。

> 说明：随机触发器图可能产生“浅层宽扇出”放大，除需求要求的嵌套深度上限外，
> 引擎与参照实现还共同实现了每语句工作量预算 `MaxWork`（默认 20000，差分中随机
> 300~20000）作为安全阀；超限同样回滚且两边标志一致。
