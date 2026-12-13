package main

import (
	"context"
	"regexp"
	"strings"
)

// A list this login may not read is not named: not as the far end of a link between lists, not among what the system
// says of itself, and not inside a piece of its source text that is sent. PostgreSQL shows every login the whole
// catalogue, so its statements ask the database's own rights check for each list. SQL Server and MySQL hide most of
// it from a restricted login, but not all of it where the login was also given the right to read source text.

// onlyReadableLinks keeps a key only where every detail it names, here and where it points, is one that was read.
func onlyReadableLinks(tables []table) {
	read := map[string]bool{}
	at := func(schema, name, detail string) string { return schema + "\x00" + name + "\x00" + detail }
	for _, t := range tables {
		for _, c := range t.Columns {
			read[at(t.Schema, t.Name, c.Name)] = true
		}
	}
	all := func(schema, name string, details []string) bool {
		for _, detail := range details {
			if !read[at(schema, name, detail)] {
				return false
			}
		}
		return true
	}
	for i := range tables {
		t := &tables[i]
		if !all(t.Schema, t.Name, t.PrimaryKey) {
			t.PrimaryKey = []string{}
		}
		kept := []foreignKey{}
		for _, k := range t.ForeignKeys {
			if all(t.Schema, t.Name, k.Columns) && all(k.RefSchema, k.RefTable, k.RefColumns) {
				kept = append(kept, k)
			}
		}
		t.ForeignKeys = kept
	}
}

// The parts of an answer that are text someone wrote into the system.
var writtenFields = []string{"definition", "text", "rule", "value", "formula"}

// keepItems rebuilds every list of items in an answer with those keep allows.
func keepItems(answer map[string]any, keep func(kind string, item map[string]any) bool) {
	for kind, value := range answer {
		items, isList := value.([]map[string]any)
		if !isList {
			continue
		}
		kept := []map[string]any{}
		for _, item := range items {
			if keep(kind, item) {
				kept = append(kept, item)
			}
		}
		answer[kind] = kept
	}
}

// withoutHiddenNames drops whatever has the name of an unreadable list in its text, as a whole word, whatever the
// capitals. A list with a common word for a name takes more with it than it need: the answer errs towards less.
func withoutHiddenNames(answer map[string]any, hidden []string) {
	quoted := []string{}
	for _, name := range hidden {
		quoted = append(quoted, regexp.QuoteMeta(name))
	}
	if len(quoted) == 0 {
		return
	}
	// "$" ends a word here: a function's body is closed by a dollar mark, with no space before it.
	named := regexp.MustCompile(`(?i)(^|[^\p{L}\p{N}_])(` + strings.Join(quoted, "|") + `)($|[^\p{L}\p{N}_])`)
	keepItems(answer, func(_ string, item map[string]any) bool {
		for _, field := range append([]string{"name"}, writtenFields...) {
			if text, ok := item[field].(string); ok && named.MatchString(text) {
				return false
			}
		}
		return true
	})
}

const sqlName = "(?:`[^`]*`|\\[[^\\]]*\\]|\"[^\"]*\"|[\\p{L}\\p{N}_$#@]+)"
const sqlQualified = sqlName + `(?:\s*\.\s*` + sqlName + `)*`

var (
	sqlReference = regexp.MustCompile(`(?i)\b(?:from|join|into|update|references)\b[\s(]*(` + sqlQualified + `)`)
	sqlNext      = regexp.MustCompile(`(?i)^(?:\s+(?:as\s+)?` + sqlName + `)?\s*,\s*(` + sqlQualified + `)`)
	sqlPart      = regexp.MustCompile(sqlName)
)

// onlyKnownReferences says whether every list a piece of source text reads from or writes to, as written, is one in
// readable (keys "schema.name" and "name", lower case). A name built up at run time is not seen.
func onlyKnownReferences(text string, readable map[string]bool) bool {
	known := func(written string) bool {
		parts := sqlPart.FindAllString(written, -1)
		for i := range parts {
			parts[i] = strings.ToLower(strings.Trim(parts[i], "`[]\""))
		}
		if len(parts) > 2 {
			parts = parts[len(parts)-2:]
		}
		key := strings.Join(parts, ".")
		// What a trigger calls the entries it was fired by, and the empty list MySQL offers.
		return readable[key] || key == "inserted" || key == "deleted" || key == "dual"
	}
	for _, at := range sqlReference.FindAllStringSubmatchIndex(text, -1) {
		if !known(text[at[2]:at[3]]) {
			return false
		}
		rest := text[at[3]:]
		for {
			next := sqlNext.FindStringSubmatchIndex(rest)
			if next == nil {
				break
			}
			if !known(rest[next[2]:next[3]]) {
				return false
			}
			rest = rest[next[3]:]
		}
	}
	return true
}

// onlyReadable holds an answer to the lists the login may read, given as (schema, name) pairs.
func onlyReadable(answer map[string]any, lists [][2]string) {
	readable := map[string]bool{}
	for _, l := range lists {
		readable[strings.ToLower(l[0]+"."+l[1])] = true
		readable[strings.ToLower(l[1])] = true
	}
	keepItems(answer, func(kind string, item map[string]any) bool {
		if list, ok := item["list"].(string); ok && !readable[strings.ToLower(list)] {
			return false
		}
		if name, ok := item["name"].(string); ok && kind == "views" && !readable[strings.ToLower(name)] {
			return false
		}
		if text, ok := item["definition"].(string); ok && !onlyKnownReferences(text, readable) {
			return false
		}
		return true
	})
}

// heldToReadable applies onlyReadable with the lists the statement names; if they cannot be asked for, nothing that
// could name a list is sent.
func heldToReadable(ctx context.Context, answer map[string]any, run func(ctx context.Context, text string, width int) ([][]*string, error), statement string) map[string]any {
	rows, err := run(ctx, statement, 2)
	if err != nil {
		keepItems(answer, func(string, map[string]any) bool { return false })
		if unread, ok := answer["unreadable"].([]string); ok {
			answer["unreadable"] = append(unread, "list rights")
		}
		return answer
	}
	lists := [][2]string{}
	for _, r := range rows {
		if r[0] != nil && r[1] != nil {
			lists = append(lists, [2]string{*r[0], *r[1]})
		}
	}
	onlyReadable(answer, lists)
	return answer
}
