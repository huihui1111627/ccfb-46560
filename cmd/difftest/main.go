// Command difftest runs the fixed-seed differential campaign: hundreds of
// randomly generated table/trigger layouts and thousands of DML statements,
// comparing the production engine against the independent reference
// implementation after every statement.
//
// Usage:
//
//	go run ./cmd/difftest [--seed=20261202] [--setups=300] [--workload=14]
package main

import (
	"flag"
	"fmt"
	"os"
	"time"

	"triggerdb/internal/difftest"
)

func main() {
	seed := flag.Int64("seed", 20261202, "master random seed (fixed)")
	setups := flag.Int("setups", 300, "number of generated schema/trigger setups (几百套)")
	workload := flag.Int("workload", 14, "DML statements per setup (几千条)")
	flag.Parse()

	fmt.Printf("=== 触发器执行层差分自测 ===\n")
	fmt.Printf("种子=%d  套数=%d  每套工作负载=%d  预期语句≈%d+\n\n",
		*seed, *setups, *workload, *setups*(*workload+12))

	start := time.Now()
	rep := difftest.Run(difftest.Options{MasterSeed: *seed, Setups: *setups, Workload: *workload})
	fmt.Printf("\n耗时 %s\n", rep.Elapsed.Round(time.Millisecond))
	fmt.Printf("套数=%d  执行语句=%d  逐条比对=%d\n", rep.SetupsRun, rep.StatementsRun, rep.Comparisons)
	fmt.Printf("成功提交=%d  回滚=%d  (深度溢出=%d, 步数预算=%d)\n", rep.Committed, rep.RolledBack, rep.DepthRollbacks, rep.BudgetRollbacks)
	if len(rep.SetupFailures) > 0 {
		fmt.Printf("\n!!! 建表/触发器阶段失败 %d 例:\n", len(rep.SetupFailures))
		for i, f := range rep.SetupFailures {
			if i >= 5 {
				fmt.Printf("... 另有 %d 例\n", len(rep.SetupFailures)-5)
				break
			}
			fmt.Println(f)
		}
		os.Exit(1)
	}
	if rep.Mismatch != nil {
		fmt.Printf("\n!!! 发现不一致:\n%+v\n", rep.Mismatch)
		fmt.Println("---- SQL ----")
		fmt.Println(rep.Mismatch.SQL)
		fmt.Println("---- engine error ----")
		fmt.Println(rep.Mismatch.EngineErr)
		fmt.Println("---- ref error ----")
		fmt.Println(rep.Mismatch.RefErr)
		if rep.Mismatch.StateDiff != "" {
			fmt.Println("---- state diff ----")
			fmt.Println(rep.Mismatch.StateDiff)
		}
		os.Exit(1)
	}
	if rep.DemoMismatch != nil {
		fmt.Printf("\n!!! 虫草演示脚本两边不一致:\n%+v\n", rep.DemoMismatch)
		fmt.Println(rep.DemoMismatch.SQL)
		fmt.Println(rep.DemoMismatch.StateDiff)
		os.Exit(1)
	}
	fmt.Printf("\n✅ 全部一致：引擎与参照实现在 %d 条语句后所有表内容、成败、深度溢出标志完全相同（含虫草演示脚本）。\n", rep.Comparisons)
	_ = start
}
