package reconcile_test

import (
	"context"
	"fmt"
	"sync"

	kitlog "github.com/go-kit/kit/log"
	"github.com/incident-io/catalog-importer/v2/client"
	"github.com/incident-io/catalog-importer/v2/output"
	"github.com/incident-io/catalog-importer/v2/reconcile"
	"github.com/samber/lo"
	"gopkg.in/guregu/null.v3"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The suite shadows the package name with a reconcile function.

var _ = Describe("Entries", func() {
	var (
		ctx    context.Context
		logger kitlog.Logger
	)
	BeforeEach(func() {
		ctx = context.Background()
		logger = kitlog.NewNopLogger()
	})

	// Set up a mock client
	type updatedEntry struct {
		id      string
		payload client.CatalogUpdateEntryPayloadV3
	}
	var (
		mockClient           reconcile.EntriesClient
		existingEntries      []client.CatalogEntryV3
		createdEntries       []client.CatalogCreateEntryPayloadV3
		updatedEntries       []updatedEntry
		bulkUpdateBatchSizes []int
		deletedEntries       []string
		mu                   sync.Mutex // Protect concurrent writes to slices
	)
	BeforeEach(func() {
		// Reset
		existingEntries = []client.CatalogEntryV3{}
		createdEntries = []client.CatalogCreateEntryPayloadV3{}
		updatedEntries = []updatedEntry{}
		bulkUpdateBatchSizes = nil
		deletedEntries = []string{}

		attrValuesFromPayload := func(payload map[string]client.CatalogEngineParamBindingPayloadV3) map[string]client.CatalogEntryEngineParamBindingV3 {
			attributeValues := map[string]client.CatalogEntryEngineParamBindingV3{}
			for k, v := range payload {
				res := client.CatalogEntryEngineParamBindingV3{}
				if v.Value != nil {
					res.Value = &client.CatalogEntryEngineParamBindingValueV3{
						Label:   lo.FromPtrOr(v.Value.Literal, ""),
						Literal: v.Value.Literal,
					}
				}
				if v.ArrayValue != nil {
					res.ArrayValue = &[]client.CatalogEntryEngineParamBindingValueV3{}
					for _, arrayVal := range *v.ArrayValue {
						*res.ArrayValue = append(*res.ArrayValue, client.CatalogEntryEngineParamBindingValueV3{
							Label:   lo.FromPtrOr(arrayVal.Literal, ""),
							Literal: arrayVal.Literal,
						})
					}
				}
				attributeValues[k] = res
			}

			return attributeValues
		}

		// Setup a mock client
		mockClient = reconcile.EntriesClient{
			GetEntries: func(ctx context.Context, catalogTypeID string, pageSize int) (*client.CatalogTypeV3, []client.CatalogEntryV3, error) {
				return &client.CatalogTypeV3{
					Id:       "type-123",
					TypeName: "Test Type",
				}, existingEntries, nil
			},
			Create: func(ctx context.Context, payload client.CatalogCreateEntryPayloadV3) (*client.CatalogEntryV3, error) {
				mu.Lock()
				createdEntries = append(createdEntries, payload)
				mu.Unlock()

				return &client.CatalogEntryV3{
					Id:              "entry-" + *payload.ExternalId,
					Name:            payload.Name,
					ExternalId:      payload.ExternalId,
					Aliases:         *payload.Aliases,
					Rank:            *payload.Rank,
					AttributeValues: attrValuesFromPayload(payload.AttributeValues),
				}, nil
			},
			Delete: func(ctx context.Context, entry *client.CatalogEntryV3) error {
				mu.Lock()
				deletedEntries = append(deletedEntries, entry.Id)
				mu.Unlock()
				return nil
			},
			BulkUpdate: func(ctx context.Context, catalogTypeID string, entries []client.PartialEntryPayloadV3, updateAttributes *[]string) error {
				mu.Lock()
				defer mu.Unlock()
				bulkUpdateBatchSizes = append(bulkUpdateBatchSizes, len(entries))
				for _, partialEntry := range entries {
					// Convert PartialEntryPayloadV3 to CatalogUpdateEntryPayloadV3 for test tracking
					payload := client.CatalogUpdateEntryPayloadV3{
						Name:             lo.FromPtrOr(partialEntry.Name, ""),
						Rank:             partialEntry.Rank,
						ExternalId:       partialEntry.ExternalId,
						Aliases:          partialEntry.Aliases,
						AttributeValues:  partialEntry.AttributeValues,
						UpdateAttributes: updateAttributes,
					}

					updatedEntries = append(updatedEntries, updatedEntry{
						id:      partialEntry.EntryId,
						payload: payload,
					})
				}
				return nil
			},
		}
	})

	// Inputs to the reconcile function
	var (
		catalogType *client.CatalogTypeV3
		outputType  *output.Output
		entryModels []*output.CatalogEntryModel
	)
	reconcile := func() error {
		return reconcile.Entries(ctx, logger, mockClient, outputType, catalogType, entryModels, nil, 100)
	}
	mustReconcile := func() {
		err := reconcile()
		Expect(err).NotTo(HaveOccurred())
	}

	When("no entries exist", func() {
		BeforeEach(func() {
			// Setup test data
			catalogType = &client.CatalogTypeV3{
				Id:       "type-123",
				TypeName: "Test Type",
			}

			outputType = &output.Output{
				Attributes: []*output.Attribute{
					{
						ID:   "attr1",
						Name: "Attribute 1",
					},
				},
			}

			entryModels = []*output.CatalogEntryModel{
				{
					Name:       "Entry 1",
					ExternalID: "ext-1",
					Rank:       100,
					Aliases:    []string{"alias1", "alias2"},
					AttributeValues: map[string]client.CatalogEngineParamBindingPayloadV3{
						"attr1": {
							Value: &client.CatalogEngineParamBindingValuePayloadV3{
								Literal: lo.ToPtr("option1"),
							},
						},
					},
				},
				{
					Name:       "Entry 2",
					ExternalID: "ext-2",
					Rank:       200,
					Aliases:    []string{"alias3"},
					AttributeValues: map[string]client.CatalogEngineParamBindingPayloadV3{
						"attr1": {
							Value: &client.CatalogEngineParamBindingValuePayloadV3{
								Literal: lo.ToPtr("option2"),
							},
						},
					},
				},
			}

		})

		It("creates all entries", func() {
			mustReconcile()

			// Verify that all entries were created
			Expect(createdEntries).To(HaveLen(2))

			// Verify the entries were created with the right data
			Expect(createdEntries[0].Name).To(Equal("Entry 1"))
			Expect(*createdEntries[0].ExternalId).To(Equal("ext-1"))
			Expect(*createdEntries[0].Rank).To(Equal(int32(100)))
			Expect(*createdEntries[0].Aliases).To(Equal([]string{"alias1", "alias2"}))

			Expect(createdEntries[1].Name).To(Equal("Entry 2"))
			Expect(*createdEntries[1].ExternalId).To(Equal("ext-2"))
			Expect(*createdEntries[1].Rank).To(Equal(int32(200)))
			Expect(*createdEntries[1].Aliases).To(Equal([]string{"alias3"}))
		})
	})

	When("entries need to be deleted", func() {
		BeforeEach(func() {
			// Setup test data
			catalogType = &client.CatalogTypeV3{
				Id:       "type-123",
				TypeName: "Test Type",
			}

			outputType = &output.Output{
				Attributes: []*output.Attribute{
					{
						ID:   "attr1",
						Name: "Attribute 1",
					},
				},
			}

			existingEntries = []client.CatalogEntryV3{
				{
					Id:         "entry-1",
					ExternalId: lo.ToPtr("ext-1"),
					Name:       "Entry 1",
					Rank:       100,
				},
				{
					Id:         "entry-2",
					ExternalId: lo.ToPtr("ext-to-delete"),
					Name:       "Entry 2",
					Rank:       200,
				},
				{
					Id:         "entry-3",
					ExternalId: lo.ToPtr("ext-to-delete-2"),
					Name:       "Entry 3",
					Rank:       300,
				},
			}

			entryModels = []*output.CatalogEntryModel{
				{
					Name:       "Entry 1",
					ExternalID: "ext-1",
					Rank:       100,
				},
				// two have been removed!
			}
		})

		It("deletes entries that are no longer in source", func() {
			mustReconcile()

			// Verify that the expected entries were deleted
			Expect(deletedEntries).To(HaveLen(2))

			// Should delete the entry with external ID that's not in models and the one without external ID
			Expect(deletedEntries).To(ConsistOf("entry-2", "entry-3"))
		})
	})

	When("entries need to be updated", func() {
		BeforeEach(func() {
			// Setup test data
			catalogType = &client.CatalogTypeV3{
				Id:       "type-123",
				TypeName: "Test Type",
			}

			outputType = &output.Output{
				Attributes: []*output.Attribute{
					{
						ID:         "attr1",
						Name:       "Attribute 1",
						SchemaOnly: false,
					},
					{
						ID:         "attr2",
						Name:       "Attribute 2 (schema only)",
						SchemaOnly: true,
					},
				},
			}

			existingEntries = []client.CatalogEntryV3{
				{
					Id:         "entry-1",
					ExternalId: lo.ToPtr("ext-1"),
					Name:       "Entry 1",
					Rank:       100,
					Aliases:    []string{"old-alias"},
					AttributeValues: map[string]client.CatalogEntryEngineParamBindingV3{
						"attr1": {
							Value: &client.CatalogEntryEngineParamBindingValueV3{
								Label:   "option-old",
								Literal: lo.ToPtr("option-old"),
							},
						},
					},
				},
				{
					Id:         "entry-2",
					ExternalId: lo.ToPtr("ext-2"),
					Name:       "Unchanged Entry",
					Rank:       200,
					Aliases:    []string{"alias"},
					AttributeValues: map[string]client.CatalogEntryEngineParamBindingV3{
						"attr1": {
							Value: &client.CatalogEntryEngineParamBindingValueV3{
								Label:   "option2",
								Literal: lo.ToPtr("option2"),
							},
						},
					},
				},
			}

			entryModels = []*output.CatalogEntryModel{
				{
					Name:       "New Name", // Changed
					ExternalID: "ext-1",
					Rank:       100,                   // Same
					Aliases:    []string{"new-alias"}, // Changed
					AttributeValues: map[string]client.CatalogEngineParamBindingPayloadV3{
						"attr1": {
							Value: &client.CatalogEngineParamBindingValuePayloadV3{
								Literal: lo.ToPtr("option-new"), // Changed
							},
						},
					},
				},
				{
					Name:       "Unchanged Entry", // Same
					ExternalID: "ext-2",
					Rank:       200,               // Same
					Aliases:    []string{"alias"}, // Same
					AttributeValues: map[string]client.CatalogEngineParamBindingPayloadV3{
						"attr1": {
							Value: &client.CatalogEngineParamBindingValuePayloadV3{
								Literal: lo.ToPtr("option2"), // Same
							},
						},
					},
				},
			}

		})

		It("updates only changed entries", func() {
			mustReconcile()

			// Verify that only changed entries were updated
			Expect(updatedEntries).To(HaveLen(1))

			// Verify the updated entry data
			Expect(updatedEntries[0].id).To(Equal("entry-1"))
			payload := updatedEntries[0].payload
			Expect(payload.Name).To(Equal("New Name"))
			Expect(*payload.ExternalId).To(Equal("ext-1"))
			Expect(*payload.Aliases).To(Equal([]string{"new-alias"}))
			Expect(payload.UpdateAttributes).NotTo(BeNil())
			Expect(*payload.UpdateAttributes).To(ConsistOf("attr1")) // schema-only attribute not included
		})
	})

	When("updating entries with different attribute types", func() {
		BeforeEach(func() {
			// Setup test data
			catalogType = &client.CatalogTypeV3{
				Id:       "type-123",
				TypeName: "Test Type",
			}

			outputType = &output.Output{
				Attributes: []*output.Attribute{
					{
						ID:         "normal_attr",
						Name:       "Normal Attribute",
						SchemaOnly: false,
					},
					{
						ID:         "schema_only_attr",
						Name:       "Schema Only Attribute",
						SchemaOnly: true,
					},
					{
						ID:                "backlink_attr",
						Name:              "Backlink Attribute",
						BacklinkAttribute: null.StringFrom("source_attr"),
					},
					{
						ID:   "path_attr",
						Name: "Path Attribute",
						Path: []string{"step1", "step2"},
					},
				},
			}

			existingEntries = []client.CatalogEntryV3{
				{
					Id:         "entry-1",
					ExternalId: lo.ToPtr("ext-1"),
					Name:       "Test Entry",
					AttributeValues: map[string]client.CatalogEntryEngineParamBindingV3{
						"normal_attr": {
							Value: &client.CatalogEntryEngineParamBindingValueV3{
								Literal: lo.ToPtr("old-value"),
							},
						},
						"schema_only_attr": {
							Value: &client.CatalogEntryEngineParamBindingValueV3{
								Literal: lo.ToPtr("dashboard-value"),
							},
						},
					},
				},
			}

			entryModels = []*output.CatalogEntryModel{
				{
					Name:       "Test Entry Updated",
					ExternalID: "ext-1",
					AttributeValues: map[string]client.CatalogEngineParamBindingPayloadV3{
						"normal_attr": {
							Value: &client.CatalogEngineParamBindingValuePayloadV3{
								Literal: lo.ToPtr("new-value"),
							},
						},
						"schema_only_attr": {
							Value: &client.CatalogEngineParamBindingValuePayloadV3{
								Literal: lo.ToPtr("should-be-ignored"),
							},
						},
						"backlink_attr": {
							Value: &client.CatalogEngineParamBindingValuePayloadV3{
								Literal: lo.ToPtr("should-be-ignored"),
							},
						},
						"path_attr": {
							Value: &client.CatalogEngineParamBindingValuePayloadV3{
								Literal: lo.ToPtr("should-be-ignored"),
							},
						},
					},
				},
			}
		})

		It("only includes payload-eligible attributes in UpdateAttributes", func() {
			mustReconcile()

			// Verify that entry was updated
			Expect(updatedEntries).To(HaveLen(1))

			// Check that only normal_attr was included in UpdateAttributes
			payload := updatedEntries[0].payload
			Expect(payload.UpdateAttributes).NotTo(BeNil())
			Expect(*payload.UpdateAttributes).To(ConsistOf("normal_attr"))

			// Verify that non-included attributes are not in the UpdateAttributes list
			Expect(*payload.UpdateAttributes).NotTo(ContainElement("schema_only_attr"))
			Expect(*payload.UpdateAttributes).NotTo(ContainElement("backlink_attr"))
			Expect(*payload.UpdateAttributes).NotTo(ContainElement("path_attr"))
		})
	})

	When("entries have duplicate external IDs", func() {
		BeforeEach(func() {
			// Setup test data
			catalogType = &client.CatalogTypeV3{
				Id:       "type-123",
				TypeName: "Test Type",
			}

			outputType = &output.Output{
				Attributes: []*output.Attribute{
					{
						ID:   "attr1",
						Name: "Attribute 1",
					},
				},
			}

			entryModels = []*output.CatalogEntryModel{
				{
					Name:       "Entry 1",
					ExternalID: "duplicate-id",
					Rank:       100,
				},
				{
					Name:       "Entry 2 (duplicate)",
					ExternalID: "duplicate-id", // Same as first entry
					Rank:       200,
				},
				{
					Name:       "Entry 3",
					ExternalID: "unique-id",
					Rank:       300,
				},
			}
		})

		It("logs but handles duplicate external IDs", func() {
			mustReconcile()

			// We don't do anything clever here, but we do log a warning
			Expect(createdEntries).To(HaveLen(3))

			// Check that the external IDs are correct
			externalIDs := []string{}
			for _, entry := range createdEntries {
				externalIDs = append(externalIDs, *entry.ExternalId)
			}

			Expect(externalIDs).To(ConsistOf("duplicate-id", "duplicate-id", "unique-id"))
		})
	})

	When("updating more than 250 entries", func() {
		BeforeEach(func() {
			catalogType = &client.CatalogTypeV3{
				Id:       "type-123",
				TypeName: "Test Type",
			}

			outputType = &output.Output{
				Attributes: []*output.Attribute{
					{ID: "attr1", Name: "Attribute 1", SchemaOnly: false},
				},
			}

			// Create 300 existing entries and models (to test chunking into 2 batches: 250, 50)
			existingEntries = []client.CatalogEntryV3{}
			entryModels = []*output.CatalogEntryModel{}

			for i := 0; i < 300; i++ {
				externalID := fmt.Sprintf("ext-%d", i)
				existingEntries = append(existingEntries, client.CatalogEntryV3{
					Id:         fmt.Sprintf("entry-%d", i),
					ExternalId: lo.ToPtr(externalID),
					Name:       fmt.Sprintf("Entry %d", i),
					Rank:       int32(i),
					AttributeValues: map[string]client.CatalogEntryEngineParamBindingV3{
						"attr1": {
							Value: &client.CatalogEntryEngineParamBindingValueV3{
								Literal: lo.ToPtr("old"),
							},
						},
					},
				})

				entryModels = append(entryModels, &output.CatalogEntryModel{
					Name:       fmt.Sprintf("Entry %d Updated", i),
					ExternalID: externalID,
					Rank:       int32(i),
					AttributeValues: map[string]client.CatalogEngineParamBindingPayloadV3{
						"attr1": {
							Value: &client.CatalogEngineParamBindingValuePayloadV3{
								Literal: lo.ToPtr("new"),
							},
						},
					},
				})
			}
		})

		It("batches updates into groups of 250", func() {
			mustReconcile()

			Expect(updatedEntries).To(HaveLen(300))
			Expect(bulkUpdateBatchSizes).To(Equal([]int{250, 50}))

			// Verify entries were processed (checking a sample)
			Expect(updatedEntries[0].payload.Name).To(Equal("Entry 0 Updated"))
			Expect(updatedEntries[299].payload.Name).To(Equal("Entry 299 Updated"))
		})

		When("the API rejects requests of more than 100 entries as too large", func() {
			var rejected []int

			BeforeEach(func() {
				rejected = nil
				update := mockClient.BulkUpdate
				mockClient.BulkUpdate = func(ctx context.Context, catalogTypeID string, entries []client.PartialEntryPayloadV3, updateAttributes *[]string) error {
					if len(entries) > 100 {
						rejected = append(rejected, len(entries))
						return &client.HTTPError{StatusCode: 413, Body: `{"type":"payload_too_large"}`}
					}

					return update(ctx, catalogTypeID, entries, updateAttributes)
				}
			})

			It("sends smaller batches until the API accepts one, and keeps the order", func() {
				mustReconcile()

				Expect(lo.Sum(bulkUpdateBatchSizes)).To(Equal(300))
				Expect(updatedEntries).To(HaveLen(300))
				Expect(updatedEntries[0].payload.Name).To(Equal("Entry 0 Updated"))
				Expect(updatedEntries[299].payload.Name).To(Equal("Entry 299 Updated"))
			})

			It("keeps later batches below the size that the API rejected", func() {
				mustReconcile()

				// The first batch of 250 and a batch of about half that size are rejected. No
				// batch after them is.
				Expect(rejected).To(HaveLen(2))
				Expect(rejected[0]).To(Equal(250))
				Expect(len(bulkUpdateBatchSizes)).To(BeNumerically("<=", 6))
			})
		})

		When("the API rejects one entry as too large", func() {
			BeforeEach(func() {
				mockClient.BulkUpdate = func(ctx context.Context, catalogTypeID string, entries []client.PartialEntryPayloadV3, updateAttributes *[]string) error {
					return &client.HTTPError{StatusCode: 413, Body: `{"type":"payload_too_large"}`}
				}
			})

			It("fails", func() {
				Expect(reconcile()).To(MatchError(ContainSubstring("unable to bulk update 1 catalog entries: status 413")))
			})
		})
	})

	When("an existing entry has an empty array attribute and source has no value", func() {
		BeforeEach(func() {
			catalogType = &client.CatalogTypeV3{
				Id:       "type-123",
				TypeName: "Test Type",
			}

			outputType = &output.Output{
				Attributes: []*output.Attribute{
					{ID: "tags", Name: "Tags", SchemaOnly: false},
				},
			}

			existingEntries = []client.CatalogEntryV3{
				{
					Id:         "entry-1",
					ExternalId: lo.ToPtr("ext-1"),
					Name:       "Entry 1",
					AttributeValues: map[string]client.CatalogEntryEngineParamBindingV3{
						"tags": {
							ArrayValue: &[]client.CatalogEntryEngineParamBindingValueV3{},
						},
					},
				},
			}

			entryModels = []*output.CatalogEntryModel{
				{
					Name:            "Entry 1",
					ExternalID:      "ext-1",
					AttributeValues: map[string]client.CatalogEngineParamBindingPayloadV3{},
				},
			}
		})

		It("does not trigger an update", func() {
			mustReconcile()
			Expect(updatedEntries).To(HaveLen(0))
		})
	})

	Describe("bulk endpoints", func() {
		var (
			bulkUpsertBatches  [][]client.CatalogCreateEntryPayloadV3
			bulkArchiveBatches [][]string
			failExternalIDs    map[string]bool
			failEntryIDs       map[string]bool
			alertRuleEntryIDs  map[string]bool
			bulkUpsertErr      error
			bulkArchiveErr     error
		)
		BeforeEach(func() {
			bulkUpsertBatches = nil
			bulkArchiveBatches = nil
			failExternalIDs = map[string]bool{}
			failEntryIDs = map[string]bool{}
			alertRuleEntryIDs = map[string]bool{}
			bulkUpsertErr = nil
			bulkArchiveErr = nil

			mockClient.BulkUpsert = func(ctx context.Context, catalogTypeID string, payloads []client.CatalogCreateEntryPayloadV3) error {
				if bulkUpsertErr != nil {
					return bulkUpsertErr
				}

				bulkUpsertBatches = append(bulkUpsertBatches, payloads)
				for _, payload := range payloads {
					if failExternalIDs[*payload.ExternalId] {
						return &client.HTTPError{StatusCode: 422, Body: `{"errors":[{"code":"invalid_value","message":"an entry with this external ID already exists"}]}`}
					}
				}

				return nil
			}
			mockClient.BulkArchive = func(ctx context.Context, catalogTypeID string, entries []client.CatalogEntryV3) error {
				if bulkArchiveErr != nil {
					return bulkArchiveErr
				}

				bulkArchiveBatches = append(bulkArchiveBatches, lo.Map(entries, func(entry client.CatalogEntryV3, _ int) string { return entry.Id }))
				for _, entry := range entries {
					if failEntryIDs[entry.Id] {
						return &client.HTTPError{StatusCode: 403, Body: `{"errors":[{"code":"restricted_attribute","message":"restricted"}]}`}
					}
					if alertRuleEntryIDs[entry.Id] {
						return &client.HTTPError{StatusCode: 422, Body: `{"errors":[{"code":"invalid_value","message":"alert rules depend on these entries"}]}`}
					}
				}

				return nil
			}

			catalogType = &client.CatalogTypeV3{Id: "type-123", TypeName: "Test Type"}
			outputType = &output.Output{}

			existingEntries = []client.CatalogEntryV3{}
			for i := range 300 {
				existingEntries = append(existingEntries, client.CatalogEntryV3{
					Id:         fmt.Sprintf("entry-old-%d", i),
					ExternalId: lo.ToPtr(fmt.Sprintf("old-%d", i)),
				})
			}

			entryModels = []*output.CatalogEntryModel{}
			for i := range 300 {
				entryModels = append(entryModels, &output.CatalogEntryModel{
					Name:       fmt.Sprintf("Entry %d", i),
					ExternalID: fmt.Sprintf("ext-%d", i),
					Rank:       int32(i),
					Aliases:    []string{},
				})
			}
		})

		It("creates entries in batches of 250", func() {
			mustReconcile()

			Expect(createdEntries).To(BeEmpty())
			Expect(bulkUpsertBatches).To(HaveLen(2))
			Expect(bulkUpsertBatches[0]).To(HaveLen(250))
			Expect(bulkUpsertBatches[1]).To(HaveLen(50))
			Expect(bulkUpsertBatches[0][0]).To(Equal(client.CatalogCreateEntryPayloadV3{
				CatalogTypeId: "type-123",
				Name:          "Entry 0",
				Rank:          lo.ToPtr(int32(0)),
				ExternalId:    lo.ToPtr("ext-0"),
				Aliases:       lo.ToPtr([]string{}),
			}))
		})

		It("archives entries in batches of 250", func() {
			mustReconcile()

			Expect(deletedEntries).To(BeEmpty())
			Expect(bulkArchiveBatches).To(HaveLen(2))
			Expect(bulkArchiveBatches[0]).To(HaveLen(250))
			Expect(bulkArchiveBatches[1]).To(HaveLen(50))
		})

		When("a batch has an invalid entry", func() {
			BeforeEach(func() {
				failExternalIDs["ext-3"] = true

				create := mockClient.Create
				mockClient.Create = func(ctx context.Context, payload client.CatalogCreateEntryPayloadV3) (*client.CatalogEntryV3, error) {
					if *payload.ExternalId == "ext-3" {
						return nil, fmt.Errorf("external ID conflict")
					}

					return create(ctx, payload)
				}
			})

			It("creates that batch one entry at a time, reporting the invalid entry", func() {
				err := reconcile()
				Expect(err).To(MatchError(ContainSubstring("unable to create catalog entry with external_id=ext-3, got error: external ID conflict")))
				Expect(err).NotTo(MatchError(ContainSubstring("external_id=ext-4,")))
				Expect(createdEntries).To(HaveLen(249))
				Expect(bulkUpsertBatches).To(HaveLen(2))
				Expect(bulkUpsertBatches[1]).To(HaveLen(50))
			})
		})

		When("a batch has entries with restricted attributes", func() {
			BeforeEach(func() {
				failEntryIDs["entry-old-7"] = true
			})

			It("deletes that batch one entry at a time", func() {
				_ = reconcile()
				Expect(deletedEntries).To(HaveLen(250))
				Expect(deletedEntries).To(ContainElement("entry-old-7"))
				Expect(bulkArchiveBatches).To(HaveLen(2))
				Expect(bulkArchiveBatches[1]).To(HaveLen(50))
			})
		})

		When("an alert rule depends on an entry in a batch", func() {
			BeforeEach(func() {
				alertRuleEntryIDs["entry-old-7"] = true

				deleteEntry := mockClient.Delete
				mockClient.Delete = func(ctx context.Context, entry *client.CatalogEntryV3) error {
					if entry.Id == "entry-old-7" {
						return fmt.Errorf("alert rules depend on it")
					}

					return deleteEntry(ctx, entry)
				}
			})

			It("deletes that batch one entry at a time, reporting the entry it can't delete", func() {
				err := reconcile()
				Expect(err).To(MatchError(ContainSubstring("unable to destroy catalog entry with id=entry-old-7, got error: alert rules depend on it")))
				Expect(err).NotTo(MatchError(ContainSubstring("id=entry-old-8,")))
				Expect(deletedEntries).To(HaveLen(249))
				Expect(deletedEntries).NotTo(ContainElement("entry-old-7"))
				Expect(bulkArchiveBatches).To(HaveLen(2))
				Expect(bulkArchiveBatches[1]).To(HaveLen(50))
			})
		})

		When("the API rejects upserts of more than 100 entries as too large", func() {
			BeforeEach(func() {
				upsert := mockClient.BulkUpsert
				mockClient.BulkUpsert = func(ctx context.Context, catalogTypeID string, payloads []client.CatalogCreateEntryPayloadV3) error {
					if len(payloads) > 100 {
						return &client.HTTPError{StatusCode: 413, Body: `{"type":"payload_too_large"}`}
					}

					return upsert(ctx, catalogTypeID, payloads)
				}
			})

			It("sends smaller batches until the API accepts one", func() {
				mustReconcile()

				Expect(createdEntries).To(BeEmpty())
				sizes := lo.Map(bulkUpsertBatches, func(batch []client.CatalogCreateEntryPayloadV3, _ int) int {
					return len(batch)
				})
				Expect(lo.Sum(sizes)).To(Equal(300))
				Expect(len(sizes)).To(BeNumerically("<=", 6))
			})

			It("creates only the batch with an invalid entry one at a time", func() {
				failExternalIDs["ext-0"] = true

				err := reconcile()
				Expect(err).NotTo(HaveOccurred())
				Expect(len(createdEntries)).To(BeNumerically("~", 62, 3))
			})
		})

		When("a whole batch fails", func() {
			BeforeEach(func() {
				bulkUpsertErr = &client.HTTPError{StatusCode: 500, Body: "boom"}
			})

			It("reports a failure for every entry in the batch", func() {
				err := reconcile()
				Expect(err).To(MatchError(ContainSubstring("unable to create catalog entry with external_id=ext-0, got error: status 500: boom")))
				Expect(err).To(MatchError(ContainSubstring("unable to create catalog entry with external_id=ext-299, got error: status 500: boom")))
				Expect(createdEntries).To(BeEmpty())
			})
		})

		When("the API key can't update entries", func() {
			BeforeEach(func() {
				bulkUpsertErr = &client.HTTPError{StatusCode: 403, Body: "forbidden"}
			})

			It("creates entries one at a time", func() {
				mustReconcile()

				Expect(createdEntries).To(HaveLen(300))
				Expect(deletedEntries).To(BeEmpty())
			})
		})

		When("the API doesn't have the bulk endpoints", func() {
			BeforeEach(func() {
				bulkUpsertErr = &client.HTTPError{StatusCode: 404, Body: "not found"}
				bulkArchiveErr = &client.HTTPError{StatusCode: 404, Body: "not found"}
			})

			It("falls back to single calls", func() {
				mustReconcile()

				Expect(deletedEntries).To(HaveLen(300))
				Expect(createdEntries).To(HaveLen(300))
			})
		})
	})
})
