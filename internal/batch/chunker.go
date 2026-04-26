package batch

// DefaultChunkSize matches DataForSEO's hard cap on most list-of-targets
// endpoints (bulk_ranks, bulk_referring_domains, keyword_overview, etc.).
const DefaultChunkSize = 100

// Chunk splits items into successive sub-slices of length size. The last
// chunk holds the remainder and may be shorter than size. size <= 0 falls
// back to DefaultChunkSize so callers can pass an entry's BatchSize verbatim
// without guarding against zero.
//
// The returned chunks share underlying memory with items — callers that
// mutate items after Chunk will see those changes in the chunks. None of the
// in-package callers do this; we noted the alias to avoid surprise if the
// helper grows callers later.
func Chunk(items []string, size int) [][]string {
	if size <= 0 {
		size = DefaultChunkSize
	}
	if len(items) == 0 {
		return nil
	}
	n := (len(items) + size - 1) / size
	out := make([][]string, 0, n)
	for i := 0; i < len(items); i += size {
		end := i + size
		if end > len(items) {
			end = len(items)
		}
		out = append(out, items[i:end])
	}
	return out
}

// CountChunks returns the number of chunks Chunk would produce for the same
// inputs, without allocating any slices. Used by --dry-run to print the API
// call count (FR-031) without committing memory for the chunks themselves.
func CountChunks(itemCount, size int) int {
	if itemCount <= 0 {
		return 0
	}
	if size <= 0 {
		size = DefaultChunkSize
	}
	return (itemCount + size - 1) / size
}
