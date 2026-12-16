package reconcile_test

import (
	"context"
	"errors"
	"sync"

	"github.com/incident-io/catalog-importer/v2/client"
	"github.com/incident-io/catalog-importer/v2/reconcile"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("PrefetchEntries", func() {
	var (
		ctx    context.Context
		cancel context.CancelFunc
		counts *listCounts
		base   reconcile.EntriesClient
	)
	BeforeEach(func() {
		ctx, cancel = context.WithCancel(context.Background())
		DeferCleanup(cancel)

		// A prefetch can still run after its spec ends, so the client holds the counts of its
		// own spec and does not read the variable that the next spec replaces.
		specCounts := &listCounts{listed: map[string]int{}}
		counts = specCounts
		base = reconcile.EntriesClient{
			GetEntries: func(ctx context.Context, catalogTypeID string, pageSize int) (*client.CatalogTypeV3, []client.CatalogEntryV3, error) {
				specCounts.add(catalogTypeID)

				if catalogTypeID == "broken" {
					return nil, nil, errors.New("list failed")
				}

				return &client.CatalogTypeV3{Id: catalogTypeID}, []client.CatalogEntryV3{{Id: "entry-of-" + catalogTypeID}}, nil
			},
		}
	})

	listCount := func(catalogTypeID string) func() int {
		specCounts := counts
		return func() int {
			return specCounts.get(catalogTypeID)
		}
	}

	It("lists each type before anything asks for it", func() {
		reconcile.PrefetchEntries(ctx, base, []string{"a", "b", "a"}, 250)

		Eventually(listCount("a")).Should(Equal(1))
		Eventually(listCount("b")).Should(Equal(1))
	})

	It("hands back the prefetched list without listing again", func() {
		cl := reconcile.PrefetchEntries(ctx, base, []string{"a"}, 250)

		catalogType, entries, err := cl.GetEntries(ctx, "a", 250)
		Expect(err).NotTo(HaveOccurred())
		Expect(catalogType.Id).To(Equal("a"))
		Expect(entries).To(ConsistOf(client.CatalogEntryV3{Id: "entry-of-a"}))
		Expect(listCount("a")()).To(Equal(1))
	})

	It("lists again when the same type is asked for a second time", func() {
		cl := reconcile.PrefetchEntries(ctx, base, []string{"a"}, 250)

		_, _, err := cl.GetEntries(ctx, "a", 250)
		Expect(err).NotTo(HaveOccurred())
		_, _, err = cl.GetEntries(ctx, "a", 250)
		Expect(err).NotTo(HaveOccurred())
		Expect(listCount("a")()).To(Equal(2))
	})

	It("lists a type that wasn't prefetched", func() {
		cl := reconcile.PrefetchEntries(ctx, base, []string{"a"}, 250)

		catalogType, _, err := cl.GetEntries(ctx, "other", 250)
		Expect(err).NotTo(HaveOccurred())
		Expect(catalogType.Id).To(Equal("other"))
	})

	It("returns the error of a prefetch that failed", func() {
		cl := reconcile.PrefetchEntries(ctx, base, []string{"broken"}, 250)

		_, _, err := cl.GetEntries(ctx, "broken", 250)
		Expect(err).To(MatchError("list failed"))
	})

	It("lists more types than it runs at once", func() {
		ids := []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j"}
		cl := reconcile.PrefetchEntries(ctx, base, ids, 250)

		for _, id := range ids {
			catalogType, _, err := cl.GetEntries(ctx, id, 250)
			Expect(err).NotTo(HaveOccurred())
			Expect(catalogType.Id).To(Equal(id))
		}
	})
})

type listCounts struct {
	mu     sync.Mutex
	listed map[string]int
}

func (c *listCounts) add(catalogTypeID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.listed[catalogTypeID]++
}

func (c *listCounts) get(catalogTypeID string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.listed[catalogTypeID]
}
