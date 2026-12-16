package reconcile

import (
	"context"
	"sync"

	"github.com/incident-io/catalog-importer/v2/client"
)

// prefetchConcurrency is how many catalog types we list at the same time. It stays well
// below the connections the API client opens, to leave room for the sync's other requests.
const prefetchConcurrency = 4

// PrefetchEntries starts to list the entries of each catalog type in the background, and
// returns a copy of cl whose GetEntries hands back those lists.
//
// Listing a large catalog type takes minutes, and so can loading its sources. The list
// needs nothing from the sources, so a sync calls this before it loads them and the two
// overlap. Without this, the list only starts once the sources have loaded.
//
// Each list is handed back once. A second GetEntries for the same type, or one for a type
// that wasn't prefetched, lists again through cl. Cancel ctx to stop the lists.
func PrefetchEntries(ctx context.Context, cl EntriesClient, catalogTypeIDs []string, pageSize int) EntriesClient {
	type prefetched struct {
		done        chan struct{}
		catalogType *client.CatalogTypeV3
		entries     []client.CatalogEntryV3
		err         error
	}

	var (
		mu       sync.Mutex
		pending  = map[string]*prefetched{}
		slots    = make(chan struct{}, prefetchConcurrency)
		original = cl.GetEntries
	)
	for _, catalogTypeID := range catalogTypeIDs {
		if _, ok := pending[catalogTypeID]; ok {
			continue
		}

		result := &prefetched{done: make(chan struct{})}
		pending[catalogTypeID] = result

		go func() {
			defer close(result.done)

			select {
			case slots <- struct{}{}:
				defer func() { <-slots }()
			case <-ctx.Done():
				result.err = ctx.Err()
				return
			}

			result.catalogType, result.entries, result.err = original(ctx, catalogTypeID, pageSize)
		}()
	}

	cl.GetEntries = func(ctx context.Context, catalogTypeID string, pageSize int) (*client.CatalogTypeV3, []client.CatalogEntryV3, error) {
		mu.Lock()
		result, ok := pending[catalogTypeID]
		delete(pending, catalogTypeID)
		mu.Unlock()

		if !ok {
			return original(ctx, catalogTypeID, pageSize)
		}

		select {
		case <-result.done:
			return result.catalogType, result.entries, result.err
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}

	return cl
}
