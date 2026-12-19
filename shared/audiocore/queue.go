package audiocore

// ReplaceVisible fills the old visible slots in order, keeping hidden items
// between them. Extra items go at the end. Positions maps each replacement
// index to its stored index, including when a track occurs more than once.
func ReplaceVisible(old []string, shown map[string]bool, replacement []string) (items []string, positions []int) {
	items = make([]string, 0, max(len(old), len(replacement)))
	put := func() {
		positions = append(positions, len(items))
		items = append(items, replacement[len(positions)-1])
	}
	for _, id := range old {
		if !shown[id] {
			items = append(items, id)
		} else if len(positions) < len(replacement) {
			put()
		}
	}
	for len(positions) < len(replacement) {
		put()
	}
	return items, positions
}
