package agent

import "regexp"

// trNumberRe matches a SAP CTS transport request or task number: the
// three-character system ID, "K", and six digits (e.g. S4UK900123,
// HFQK902166). Anything else is rejected before it reaches ADT or a SQL
// literal.
var trNumberRe = regexp.MustCompile(`^[A-Z0-9]{3}K[0-9]{6}$`)

// ValidTRNumber reports whether s is a well-formed transport number.
func ValidTRNumber(s string) bool { return trNumberRe.MatchString(s) }
