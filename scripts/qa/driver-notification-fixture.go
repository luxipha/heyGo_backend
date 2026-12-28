//go:build ignore

// Creates a clearly labelled inbox fixture for one local synthetic Driver.
// Campaign fanout is tested separately against a disposable database.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/luxipha/heyGo_backend/shared/messaging"
	"net/url"
	"os"
	"time"
)

func main() {
	owner := flag.String("driver", "", "Synthetic Driver UUID")
	kind := flag.String("type", "promotion", "promotion or announcement")
	flag.Parse()
	if uuid.Validate(*owner) != nil || (*kind != "promotion" && *kind != "announcement") {
		panic("valid synthetic Driver and supported fixture type required")
	}
	dsn := os.Getenv("DATABASE_URL")
	u, err := url.Parse(dsn)
	if err != nil || u.Hostname() != "127.0.0.1" || u.Port() != "55439" || u.Path != "/heygo_rider_staging" {
		panic("only the named isolated local database is supported")
	}
	for key := range u.Query() {
		if key != "sslmode" && key != "connect_timeout" {
			panic("database overrides forbidden")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, dsn)
	must(err)
	defer pool.Close()
	var synthetic bool
	must(pool.QueryRow(ctx, `SELECT email LIKE 'e2e-%@simulation.heygo.invalid' AND roles @> ARRAY['driver']::text[] FROM users WHERE id=$1::uuid`, *owner).Scan(&synthetic))
	if !synthetic {
		panic("synthetic Driver required")
	}
	tx, err := pool.Begin(ctx)
	must(err)
	defer tx.Rollback(ctx)
	source := "qa-notification:" + uuid.NewString()
	title := "QA promotion: notification check"
	if *kind == "announcement" {
		title = "QA announcement: notification check"
	}
	title += " " + uuid.NewString()[:8]
	n := messaging.InboxNotification{Type: *kind, Title: title, Message: "Synthetic test alert. No offer or reward is being applied.", Data: json.RawMessage(`{"qaFixture":true}`)}
	must(messaging.AppendNotificationTx(ctx, tx, *owner, source, n))
	must(tx.Commit(ctx))
	var id int64
	must(pool.QueryRow(ctx, `SELECT id FROM driver_notifications WHERE driver_id=$1::uuid AND source_event_id=$2`, *owner, source).Scan(&id))
	out, _ := json.Marshal(map[string]any{"notificationId": id, "type": *kind, "title": title, "scope": "labelled inbox fixture through production EventStore; no Admin broadcast or lifecycle change"})
	fmt.Println(string(out))
}
func must(err error) {
	if err != nil {
		panic(err)
	}
}
