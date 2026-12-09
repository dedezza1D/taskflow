package pii

// Locator converts between absolute byte offsets in a text and the
// line-relative positions a Finding carries.
type Locator struct{ lineStarts []int }

func NewLocator(text string) *Locator { return &Locator{lineStarts: computeLineStarts(text)} }

func (l *Locator) Finding(category string, start, end int) Finding {
	line, lineStart := lineFor(l.lineStarts, start)
	return Finding{Category: category, Line: line, Start: start - lineStart, End: end - lineStart, Length: end - start}
}

// Offset returns where f starts in the text, or -1 for a line the text lacks.
func (l *Locator) Offset(f Finding) int {
	if f.Line < 1 || f.Line > len(l.lineStarts) {
		return -1
	}
	return l.lineStarts[f.Line-1] + f.Start
}
