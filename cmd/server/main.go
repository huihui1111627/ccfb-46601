package main

import (
	"flag"
	"fmt"
	"log"
	"net/http"

	"clockmerge/internal/rdb"
	"clockmerge/internal/server"
	"clockmerge/internal/web"
)

func main() {
	addr := flag.String("addr", ":8080", "HTTP 监听地址")
	flag.Parse()

	db := rdb.NewDB()
	srv := server.New(db, web.IndexHTML)

	fmt.Printf("钟楼报时合并写入演示台已启动: http://localhost%s\n", *addr)
	fmt.Println("打开浏览器输入语句查看执行计划；API: POST /api/exec, GET /api/events (SSE)")
	if err := http.ListenAndServe(*addr, srv.Routes()); err != nil {
		log.Fatal(err)
	}
}
