package main

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// What a system says of itself is gathered part by part: a part the login may not see is said, not fatal.
func TestGatherSelfKeepsWhatCouldBeRead(t *testing.T) {
	text := func(s string) *string { return &s }
	run := func(_ context.Context, query string, width int) ([][]*string, error) {
		switch {
		case strings.Contains(query, "pg_views"):
			return [][]*string{{text("open_orders"), text("select  *\n from orders")}}, nil
		case strings.Contains(query, "pg_description"):
			return [][]*string{{text("orders"), nil, text("Orders from customers")}, {text("orders"), text("due_on"), text("When payment is due")}}, nil
		case strings.Contains(query, "reltuples"):
			return [][]*string{{text("orders"), text("1200"), text("2026-11-20 10:00:00")}}, nil
		case strings.Contains(query, "pg_proc"):
			return nil, errors.New("permission denied")
		}
		return [][]*string{}, nil
	}
	got := gatherSelf(context.Background(), pgSelfParts([]string{"sales", "bad;name"}), run)
	if views := got["views"].([]map[string]any); len(views) != 1 || views[0]["definition"] != "select * from orders" {
		t.Fatalf("views: %v", views)
	}
	comments := got["comments"].([]map[string]any)
	if len(comments) != 2 || comments[1]["detail"] != "due_on" || comments[0]["detail"] != nil {
		t.Fatalf("comments: %v", comments)
	}
	counts := got["counts"].([]map[string]any)
	if counts[0]["rows"] != int64(1200) || counts[0]["lastWritten"] != "2026-11-20" {
		t.Fatalf("counts: %v", counts)
	}
	if unreadable := got["unreadable"].([]string); len(unreadable) != 1 || unreadable[0] != "routines" {
		t.Fatalf("unreadable: %v", unreadable)
	}
	// Only plain schema names reach a statement.
	if strings.Contains(pgSelfParts([]string{"bad;name"})[0].text, "bad;name") {
		t.Fatal("a schema name that is not plain reached a statement")
	}
}

func TestDropSizesLeavesTheRest(t *testing.T) {
	answer := map[string]any{"counts": []map[string]any{{"list": "bookings", "rows": int64(613)}}, "views": []map[string]any{{"name": "v"}}}
	dropSizes(answer)
	if got := answer["counts"].([]map[string]any); len(got) != 0 {
		t.Fatalf("sizes left: %v", got)
	}
	if got := answer["views"].([]map[string]any); len(got) != 1 {
		t.Fatalf("the rest was lost: %v", got)
	}
}
