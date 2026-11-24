// Package archtest enforces the dependency rules of module-design.md §2 as a test: stages never
// import each other, leaf packages import nothing internal, and only the standard library, pgx
// and go-redis may be imported (D-32). A new internal package must be added to the rule table,
// so every new dependency edge is a reviewed decision.
package archtest
