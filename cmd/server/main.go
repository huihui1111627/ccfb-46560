// Command server starts the trigger-chain console: the in-memory database
// with WAL persistence and the embedded web UI.
//
//	go run ./cmd/server [-addr=127.0.0.1:8090] [-data=data]
package main

import (
	"flag"
	"log"
	"net/http"
	"path/filepath"

	"triggerdb/internal/demo"
	"triggerdb/internal/engine"
	"triggerdb/internal/model"
	"triggerdb/internal/wal"
	"triggerdb/internal/web"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:8090", "HTTP listen address")
	dataDir := flag.String("data", "data", "directory for wal.log")
	flag.Parse()

	db := engine.New(model.DefaultConfig())

	logPath := filepath.Join(*dataDir, "wal.log")
	records, err := wal.ReadRecords(logPath)
	if err != nil {
		log.Fatalf("读取 WAL 失败: %v", err)
	}
	var wl *wal.Log
	if len(records) > 0 {
		for i, sql := range records {
			if err := db.ExecuteReplay(sql); err != nil {
				log.Fatalf("重放 WAL 第 %d 条失败: %v", i+1, err)
			}
		}
		wl, err = wal.Open(*dataDir)
		if err != nil {
			log.Fatalf("打开 WAL 失败: %v", err)
		}
		db.SetCommitLog(wl)
		log.Printf("已从 %s 重放 %d 条已提交语句", logPath, len(records))
	} else {
		wl, err = wal.Open(*dataDir)
		if err != nil {
			log.Fatalf("创建 WAL 失败: %v", err)
		}
		db.SetCommitLog(wl)
		results := db.ExecuteScript(demo.SQL())
		for _, res := range results {
			if !res.OK {
				log.Fatalf("演示种子执行失败: %s\n%s", res.SQL, res.ParseError)
			}
		}
		log.Printf("首次启动：已写入虫草收购站演示种子 %d 条语句到 %s", len(results), logPath)
	}

	srv := web.New(db, wl, *dataDir)
	log.Printf("虫草收购站 · 触发器连锁执行台已启动: http://%s/", *addr)
	if err := http.ListenAndServe(*addr, srv.Handler()); err != nil {
		log.Fatal(err)
	}
}
