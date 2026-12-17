package reconcile

import "encoding/json"

// bodyBudget learns, during one reconcile, how large a request the API accepts. The API
// has a limit on the size of a request body and answers 413 above it. The importer does
// not know the limit, and an upload that gets a 413 is wasted. After the first 413, later
// batches stay below a size that is known or likely to pass.
type bodyBudget struct {
	rejected int // Smallest size that got a 413. 0 if there was no 413.
	accepted int // Largest size the API accepted after a 413.
}

// limit is the largest batch size in bytes to send, or 0 for no limit.
func (b *bodyBudget) limit() int {
	if b.rejected == 0 {
		return 0
	}

	return max(b.accepted, b.rejected/2)
}

func (b *bodyBudget) reject(size int) {
	if b.rejected == 0 || size < b.rejected {
		b.rejected = size
	}
	if b.accepted >= b.rejected {
		b.accepted = 0
	}
}

func (b *bodyBudget) accept(size int) {
	if b.rejected != 0 && size < b.rejected && size > b.accepted {
		b.accepted = size
	}
}

// takeBatch returns the items at the start of the list that fit in maxCount items and,
// if maxBytes is not 0, in maxBytes of JSON. It returns one item or more, so an item
// that is larger than maxBytes is a batch on its own.
func takeBatch[T any](items []T, maxCount, maxBytes int) []T {
	count := min(maxCount, len(items))
	if maxBytes == 0 {
		return items[:count]
	}

	size := 0
	for idx := range count {
		size += jsonSize(items[idx])
		if size > maxBytes && idx > 0 {
			return items[:idx]
		}
	}

	return items[:count]
}

// batchSize is the size of the items as JSON. It leaves out the fixed parts of the
// request body, which are small and the same for each batch.
func batchSize[T any](items []T) int {
	size := 0
	for _, item := range items {
		size += jsonSize(item)
	}

	return size
}

func jsonSize(item any) int {
	data, err := json.Marshal(item)
	if err != nil {
		return 0
	}

	return len(data)
}
