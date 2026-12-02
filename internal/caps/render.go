package caps

import "strings"

// Render joins a result's header and rows under one observation cap.
//
// The header always survives: when it alone overruns the cap it is cut,
// with an ellipsis. Rows fill the remaining room in order; the row that
// does not fit, and every row after it, is replaced by an elision notice.
// A limit of zero means the observation maximum.
func Render(header string, rows []string, limit int) string {
	if limit <= 0 {
		limit = ObservationMax
	}
	remaining := limit - RuneCount(header)
	if remaining < 0 {
		return RunePrefix(header, limit-1) + "…"
	}
	var out strings.Builder
	out.WriteString(header)
	for i, row := range rows {
		const notice = "\n[more results elided]"
		width := RuneCount(row) + 1
		if width > remaining || i+1 < len(rows) && width+len(notice) > remaining {
			if len(notice) <= remaining {
				out.WriteString(notice)
			}
			break
		}
		out.WriteByte('\n')
		out.WriteString(row)
		remaining -= width
	}
	return out.String()
}
