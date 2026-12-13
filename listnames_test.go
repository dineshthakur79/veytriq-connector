package main

import "testing"

func TestAListThatMayNotBeReadIsNotNamed(t *testing.T) {
	links := []table{
		{Schema: "s", Name: "orders", Columns: []column{{Name: "id"}, {Name: "client"}, {Name: "owner"}}, PrimaryKey: []string{"id"},
			ForeignKeys: []foreignKey{{[]string{"client"}, "s", "client", []string{"id"}}, {[]string{"owner"}, "s", "staff", []string{"id"}}}},
		{Schema: "s", Name: "client", Columns: []column{{Name: "id"}}, PrimaryKey: []string{"id"}},
	}
	onlyReadableLinks(links)
	if keys := links[0].ForeignKeys; len(keys) != 1 || keys[0].RefTable != "client" {
		t.Fatalf("links: %v", keys)
	}

	answer := map[string]any{"unreadable": []string{}, "comments": []map[string]any{
		{"list": "orders", "text": "Copied from Payroll each night"},
		{"list": "orders", "text": "Payrolls are another matter"},
		{"list": "orders", "text": "$f$select 1 from cv.payroll$f$"},
	}}
	withoutHiddenNames(answer, []string{"payroll"})
	if left := answer["comments"].([]map[string]any); len(left) != 1 || left[0]["text"] != "Payrolls are another matter" {
		t.Fatalf("comments: %v", left)
	}

	lists := [][2]string{{"dbo", "orders"}, {"dbo", "client"}}
	for text, kept := range map[string]bool{
		"select * from dbo.orders o join [dbo].[client] c on 1=1":   true,
		"select * from `dbo`.`orders`":                              true,
		"select * from (orders join client on 1=1)":                 true,
		"update orders set x = 1 from inserted":                     true,
		"select * from dbo.payroll":                                 false,
		"select * from orders o, payroll p":                         false,
		"select * from orders join other.client on 1=1":             false,
		"insert into payroll (a) select a from orders":              false,
		"select * from orders where x in (select y from [Payroll])": false,
	} {
		answer := map[string]any{
			"views":    []map[string]any{{"name": "orders", "definition": text}, {"name": "payroll", "definition": "select 1"}},
			"counts":   []map[string]any{{"list": "orders"}, {"list": "payroll"}},
			"routines": []map[string]any{{"name": "p", "definition": text}},
		}
		onlyReadable(answer, lists)
		want := 0
		if kept {
			want = 1
		}
		if len(answer["views"].([]map[string]any)) != want || len(answer["routines"].([]map[string]any)) != want || len(answer["counts"].([]map[string]any)) != 1 {
			t.Errorf("%s: %v", text, answer)
		}
	}
}
