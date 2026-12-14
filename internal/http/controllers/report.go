package controllers

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/nifty-bytes/schema-controller/internal/models"
)

// wantsText is true for clients (CI logs) that asked for a readable report.
func wantsText(r *http.Request) bool {
	return strings.Contains(r.Header.Get("Accept"), "text/plain")
}

// report renders a result for a CI log or a pull request comment (Markdown),
// followed by one section per extra database.
func report(res *models.Result) string {
	var b strings.Builder
	one(&b, res)
	for _, d := range res.Databases {
		one(&b, d)
	}
	return b.String()
}

func one(b *strings.Builder, res *models.Result) {
	verb := map[string]string{
		models.StatusPlanned:   "Plan",
		models.StatusApplied:   "Applied",
		models.StatusUnchanged: "No schema changes",
		models.StatusRefused:   "Refused",
		models.StatusFailed:    "Failed",
	}[res.Status]
	name := res.App
	if res.Database != "" {
		name += " (database " + res.Database + ")"
	}
	fmt.Fprintf(b, "### %s: %s", verb, name)
	if res.Tag != "" {
		fmt.Fprintf(b, " @ %s", res.Tag)
	}
	b.WriteString("\n\n")
	if res.Error != "" {
		fmt.Fprintf(b, "**%s**\n\n", res.Error)
	}
	if p := res.Plan; p != nil {
		if len(p.Destructive) > 0 {
			b.WriteString("> [!WARNING]\n> These statements drop objects or revoke privileges. A deploy refuses them unless blueprint.yaml sets `database.allowDestructive: true`.\n\n")
			fence(b, "sql", strings.Join(p.Destructive, "\n"))
		}
		if p.Steps == 0 {
			b.WriteString("The live database already matches the schema files.\n\n")
		} else {
			fmt.Fprintf(b, "%d statement(s):\n\n", p.Steps)
			fence(b, "sql", p.SQL)
		}
	}
	if res.Timescale {
		b.WriteString("`timescale.sql` ran.\n\n")
	}
	if res.Log != "" {
		fence(b, "", res.Log)
	}
}

func fence(b *strings.Builder, lang, body string) {
	fmt.Fprintf(b, "```%s\n%s\n```\n\n", lang, strings.TrimRight(body, "\n"))
}
