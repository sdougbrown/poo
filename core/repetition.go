package core

// Repetition identifies the turn whose reasoning stopped making progress.
type Repetition struct {
	RunID string
	Turn  int
}

// repeatingReasoning checks a bounded suffix for at least four exact copies
// of a passage, spanning at least 2 KiB. Delta boundaries do not matter.
func repeatingReasoning(text string) bool {
	const minSpan = 2048
	if len(text) < minSpan {
		return false
	}
	end := len(text)
	for period := 1; period <= 1024; period++ {
		copies := max(4, (minSpan+period-1)/period)
		if copies*period > end {
			continue
		}
		last := text[end-period:]
		for n := 2; n <= copies; n++ {
			if text[end-n*period:end-(n-1)*period] != last {
				break
			}
			if n == copies {
				return true
			}
		}
	}
	return false
}
