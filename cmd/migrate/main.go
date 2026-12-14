package main

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/studio-hub/studio-hub/internal/config"
	"github.com/studio-hub/studio-hub/internal/db"
)

func main() {
	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("load config: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	gdb, err := db.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		log.Fatalf("connect database: %v", err)
	}
	defer func() { _ = db.Close(gdb) }()

	applied, err := db.Migrate(ctx, gdb)
	if err != nil {
		log.Fatalf("run migrations: %v", err)
	}

	if len(applied) == 0 {
		fmt.Println("migrations up to date (0 newly applied)")
		return
	}
	for _, v := range applied {
		fmt.Printf("applied migration: %s\n", v)
	}
}
