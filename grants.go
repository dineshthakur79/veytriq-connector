package main

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// The database's own enforcement (spec 34.5): a script the customer's database administrator runs to make a login
// that can only read the lists and details approved on this computer. Whatever text arrives, the database itself
// refuses the rest. Grants are the floor; the connector's own checks (policy.go) are on top of them.
//
// The script is written from the policy in force here, never from what the cloud sends. Details whose values never
// leave this machine are not granted at all. The password is left for the administrator to choose: the connector
// never writes one.

var safeLogin = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,62}$`)

func quoteFor(engine string) func(string) string {
	switch engine {
	case "mysql":
		return func(id string) string { return "`" + strings.ReplaceAll(id, "`", "``") + "`" }
	case "sqlserver":
		return func(id string) string { return "[" + strings.ReplaceAll(id, "]", "]]") + "]" }
	default:
		return func(id string) string { return `"` + strings.ReplaceAll(id, `"`, `""`) + `"` }
	}
}

// grantsScript writes the script for one engine ("postgresql", "mysql" or "sqlserver"). It says plainly when
// nothing has been approved here yet.
func grantsScript(engine string, p *Policy, login string) (string, error) {
	if !safeLogin.MatchString(login) {
		return "", fmt.Errorf("the login's name may hold letters, digits and _ only")
	}
	if p == nil || len(p.Lists) == 0 {
		return "", fmt.Errorf("nothing has been approved on this computer yet, so there is nothing to grant")
	}
	q := quoteFor(engine)
	withheld := map[string]bool{}
	for _, w := range p.Withheld {
		withheld[lower(w)] = true
	}
	names := make([]string, 0, len(p.Lists))
	for name := range p.Lists {
		names = append(names, name)
	}
	sort.Strings(names)
	schemas := map[string]bool{}
	var b strings.Builder
	line := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	comment := "--"
	line("%s A login for the Veytriq connector that can only read what was approved on this computer.", comment)
	line("%s Written by the connector from the approval in force (%s). Read it, change it if you wish, and keep it.", comment, policyHash(p)[:12])
	line("%s Choose the password yourself, then type the same login and password into the connector.", comment)
	line("%s Names are written as the approval holds them, in lower case: where your system's names differ in case, use its own.", comment)
	line("")
	switch engine {
	case "mysql":
		line("CREATE USER '%s'@'%%' IDENTIFIED BY '<choose a password>';", login)
	case "sqlserver":
		line("CREATE LOGIN %s WITH PASSWORD = '<choose a password>';", q(login))
		line("CREATE USER %s FOR LOGIN %s;", q(login), q(login))
	default:
		line("CREATE ROLE %s LOGIN PASSWORD '<choose a password>';", q(login))
		line("ALTER ROLE %s SET default_transaction_read_only = on;", q(login))
	}
	line("")
	for _, name := range names {
		list := p.Lists[name]
		schema, table, found := strings.Cut(name, ".")
		if !found {
			schema, table = "", name
		}
		var details []string
		for _, d := range list.Details {
			if !withheld[lower(name+"."+d)] {
				details = append(details, d)
			}
		}
		sort.Strings(details)
		target := q(table)
		if schema != "" {
			target = q(schema) + "." + q(table)
			schemas[schema] = true
		}
		if len(details) == 0 {
			line("%s %s: approved to be counted only. Counting needs one detail; grant its key by hand if you want it counted.", comment, name)
			continue
		}
		cols := make([]string, len(details))
		for i, d := range details {
			cols[i] = q(d)
		}
		switch engine {
		case "sqlserver":
			line("GRANT SELECT ON %s (%s) TO %s;", target, strings.Join(cols, ", "), q(login))
		case "mysql":
			line("GRANT SELECT (%s) ON %s TO '%s'@'%%';", strings.Join(cols, ", "), target, login)
		default:
			line("GRANT SELECT (%s) ON %s TO %s;", strings.Join(cols, ", "), target, q(login))
		}
	}
	if engine == "postgresql" || engine == "" {
		var list []string
		for s := range schemas {
			list = append(list, s)
		}
		sort.Strings(list)
		if len(list) > 0 {
			line("")
			for _, s := range list {
				line("GRANT USAGE ON SCHEMA %s TO %s;", q(s), q(login))
			}
			// Where everyone may make lists in a schema (PostgreSQL before 15 did so in public, and databases restored
			// from such a dump still do), this login can too, and the connector will not read with it. Taking that from
			// everyone changes every login in the database, so it is the owner's choice, not this script's.
			// Only plain names go into these comment lines: a name holding a line break could not be left inside one.
			var plain []string
			for _, s := range list {
				if plainName.MatchString(s) {
					plain = append(plain, s)
				}
			}
			list = plain
			line("")
			line("%s If the connector says this login can change things, everyone may make lists in a schema, so this login", comment)
			line("%s can too. Where this says true, it can:", comment)
			for _, s := range list {
				line("%s   SELECT has_schema_privilege('%s', '%s', 'CREATE');", comment, login, strings.ReplaceAll(s, "'", "''"))
			}
			line("%s Stopping it takes that right from every login in the database, so it is your choice. To do so, run:", comment)
			for _, s := range list {
				line("%s   REVOKE CREATE ON SCHEMA %s FROM PUBLIC;", comment, q(s))
			}
		}
	}
	if len(p.Withheld) > 0 {
		line("")
		line("%s Not granted, because their values never leave this computer: %s.", comment, strings.Join(p.Withheld, ", "))
	}
	return b.String(), nil
}
