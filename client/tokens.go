package client

import "fmt"

// Tokens writes a token count the way a footer or a statusline has room
// for: whole counts below a thousand, one decimal into the next unit,
// whole units above — 950, 1.2k, 34k, 1.5M, 12M. A count below zero is
// no reading at all, and takes the mark a missing reading carries.
func Tokens(n int) string {
	switch {
	case n < 0:
		return "?"
	case n < 1000:
		return fmt.Sprintf("%d", n)
	case n < 10_000:
		return fmt.Sprintf("%.1fk", float64(n)/1000)
	case n < 1_000_000:
		return fmt.Sprintf("%dk", n/1000)
	case n < 10_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
	}
	return fmt.Sprintf("%dM", n/1_000_000)
}
