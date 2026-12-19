package contracts

// CompositionRootsReachable reports whether every model requiring an owner
// can be reached from a model that may exist without one. For a single tenant,
// parts maps whole models to part models across all active managed compositions,
// including optional ones. A cycle is feasible if it has an entry from a root.
func CompositionRootsReachable(parts map[string][]string, required map[string]bool) bool {
	reached := make(map[string]bool)
	var queue []string
	for source := range parts {
		if !required[source] {
			reached[source] = true
			queue = append(queue, source)
		}
	}
	for i := 0; i < len(queue); i++ {
		for _, target := range parts[queue[i]] {
			if !reached[target] {
				reached[target] = true
				queue = append(queue, target)
			}
		}
	}
	for target, mandatory := range required {
		if mandatory && !reached[target] {
			return false
		}
	}
	return true
}
