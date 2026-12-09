package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/alecthomas/kingpin/v2"
	"github.com/fatih/color"
	kitlog "github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/google/uuid"
	"github.com/pkg/errors"
	"github.com/samber/lo"
	"github.com/schollz/progressbar/v3"
	"golang.org/x/time/rate"

	"github.com/incident-io/catalog-importer/v2/client"
	"github.com/incident-io/catalog-importer/v2/config"
	"github.com/incident-io/catalog-importer/v2/output"
	"github.com/incident-io/catalog-importer/v2/reconcile"
	"github.com/incident-io/catalog-importer/v2/source"
)

type SyncOptions struct {
	ConfigFile                string
	APIEndpoint               string
	APIKey                    string
	Targets                   []string
	SampleLength              int
	DryRun                    bool
	Prune                     bool
	AllowDeleteAll            bool
	SourceRepoUrl             string
	CatalogEntriesAPIPageSize int
	NoProgress                bool
	JSTimeout                 time.Duration
}

func (opt *SyncOptions) Bind(cmd *kingpin.CmdClause) *SyncOptions {
	cmd.Flag("config", "Config file in either Jsonnet, YAML or JSON (e.g. importer.jsonnet)").
		StringVar(&opt.ConfigFile)
	cmd.Flag("api-endpoint", "Endpoint of the incident.io API").
		Default("https://api.incident.io").
		Envar("INCIDENT_ENDPOINT").
		StringVar(&opt.APIEndpoint)
	cmd.Flag("api-key", "API key for incident.io").
		Envar("INCIDENT_API_KEY").
		StringVar(&opt.APIKey)
	cmd.Flag("source-repo-url", "URL of repo where catalog is being managed").
		Envar("SOURCE_REPO_URL").
		StringVar(&opt.SourceRepoUrl)
	cmd.Flag("target", `Restrict running to only these outputs (e.g. Custom["Customer"])`).
		StringsVar(&opt.Targets)
	cmd.Flag("sample-length", "How many character to sample when logging about invalid source entries (for --debug only)").
		Default("256").
		IntVar(&opt.SampleLength)
	cmd.Flag("dry-run", "Only calculate the changes needed and print the diff, don't actually make changes").
		Default("false").
		BoolVar(&opt.DryRun)
	cmd.Flag("prune", "Remove catalog types that are no longer in the config").
		BoolVar(&opt.Prune)
	cmd.Flag("allow-delete-all", "Allow removing all entries from a catalog entry").
		BoolVar(&opt.AllowDeleteAll)
	cmd.Flag("catalog-entries-api-page-size", "The page size to use when listing catalog entries from the API").
		Envar("CATALOG_ENTRIES_API_PAGE_SIZE").
		Default("250").
		IntVar(&opt.CatalogEntriesAPIPageSize)
	cmd.Flag("no-progress", "Disable progress bars (useful for cron jobs and output redirection)").
		BoolVar(&opt.NoProgress)
	cmd.Flag("js-timeout", "Per-evaluation timeout for JavaScript source expressions (e.g. 500ms, 2s). Increase for large catalogs whose expressions need longer to evaluate.").
		Envar("CATALOG_IMPORTER_JS_TIMEOUT").
		Default("250ms").
		DurationVar(&opt.JSTimeout)

	return opt
}

func (opt *SyncOptions) Run(ctx context.Context, logger kitlog.Logger, cfg *config.Config) error {
	if opt.Prune && opt.DryRun {
		return errors.New("cannot use --dry-run with --prune")
	}
	if opt.Prune && len(opt.Targets) > 0 {
		return errors.New("cannot use --targets with --prune")
	}
	if opt.JSTimeout <= 0 {
		return errors.New("--js-timeout must be greater than zero")
	}

	// If you're dry-running, and you have set --quiet, you're going to have a bad
	// time because the whole point of a dry run is to produce output!
	if *quiet && opt.DryRun {
		*quiet = false
		OUT("WARNING: --quiet has been ignored because --dry-run is set")
	}

	// Load config if it hasn't been provided.
	if cfg == nil {
		var err error
		cfg, err = loadConfigOrError(ctx, opt.ConfigFile)
		if err != nil {
			return err
		}
	}
	{
		if len(opt.Targets) > 0 {
			OUT("⊕ Filtering config to targets (%s)", strings.Join(opt.Targets, ", "))
			cfg = cfg.Filter(opt.Targets)
		}
		var outputs, sources int
		for _, pipeline := range cfg.Pipelines {
			outputs += len(pipeline.Outputs) + len(pipeline.SyncedTypeOutputs)
			sources += len(pipeline.Sources)
		}
		OUT("✔ Loaded config (%d pipelines, %d sources, %d outputs)", len(cfg.Pipelines), outputs, sources)
	}

	clientOptions := []client.ClientOption{}
	if opt.DryRun {
		OUT("⛨ --dry-run is set, building a read-only client")
		clientOptions = append(clientOptions, client.WithReadOnly())
	}

	// Build incident.io client
	cl, err := client.New(ctx, opt.APIKey, opt.APIEndpoint, Version(), logger, clientOptions...)
	if err != nil {
		return err
	}

	// Load existing catalog types
	result, err := cl.CatalogV3ListTypesWithResponse(ctx)
	if err != nil {
		return errors.Wrap(err, "listing catalog types")
	}
	OUT("✔ Connected to incident.io API (%s)", opt.APIEndpoint)

	existingCatalogTypes := []client.CatalogTypeV3{}
	unmanagedCatalogTypes := []client.CatalogTypeV3{}
	for _, catalogType := range result.JSON200.CatalogTypes {
		logger := kitlog.With(logger,
			"catalog_type_id", catalogType.Id,
			"catalog_type_name", catalogType.Name,
		)

		syncID, ok := catalogType.Annotations[AnnotationSyncID]
		if !ok {
			if (catalogType.SourceRepoUrl == nil || *catalogType.SourceRepoUrl == "") && catalogType.IsEditable {
				level.Debug(logger).Log("msg", "catalog type is editable and unmanaged",
					"catalog_type_id", catalogType.Id)
				unmanagedCatalogTypes = append(unmanagedCatalogTypes, catalogType)
			} else {
				level.Debug(logger).Log("msg", "ignoring catalog type as it managed elsewhere")
			}
		} else if syncID != cfg.SyncID {
			logger.Log("msg", "ignoring catalog type as it is managed by a different importer",
				"catalog_type_sync_id", syncID)
		} else {
			existingCatalogTypes = append(existingCatalogTypes, catalogType)
		}
	}

	logger.Log("msg", "found managed catalog types",
		"catalog_types", strings.Join(lo.Map(existingCatalogTypes, func(ct client.CatalogTypeV3, _ int) string {
			return ct.TypeName
		}), ", "))
	OUT("✔ Found %d catalog types, with %d that match our sync ID (%s)",
		len(result.JSON200.CatalogTypes), len(existingCatalogTypes), cfg.SyncID)

	// Check every synced type output against its catalog type before we write anything, so
	// a config mistake can't leave a sync half done.
	syncedTypes, err := resolveSyncedTypes(cfg.SyncedTypeOutputs(), result.JSON200.CatalogTypes)
	if err != nil {
		return err
	}

	// Remove unmanaged types
	if opt.Prune {
		OUT("\n↻ Prune enabled (--prune), removing types that are no longer in config...")

		toDestroy := []client.CatalogTypeV3{}
	nextCatalogType:
		for _, existingCatalogType := range existingCatalogTypes {
			logger := kitlog.With(logger,
				"type_name", existingCatalogType.TypeName,
				"catalog_type_id", existingCatalogType.Id,
			)

			for _, confType := range cfg.AllOutputTypes() {
				if confType.TypeName == existingCatalogType.TypeName {
					level.Debug(logger).Log("catalog type already exists")
					continue nextCatalogType
				}
			}

			toDestroy = append(toDestroy, existingCatalogType)
		}

		if len(toDestroy) == 0 {
			OUT("  ✔ Nothing to remove!")
		} else {
			for _, catalogType := range toDestroy {
				logger.Log("msg", "found catalog type for this sync ID that is no longer in config, removing")
				_, err := cl.CatalogV3DestroyTypeWithResponse(ctx, catalogType.Id)
				if err != nil {
					return errors.Wrap(err, "removing catalog type")
				}
				OUT("  ⌫ %s", catalogType.TypeName)
			}
		}
	}

	// Create missing catalog types
	OUT("\n↻ Creating catalog types that don't yet exist...")
createCatalogType:
	for _, model := range cfg.AllOutputTypes() {
		logger := kitlog.With(logger, "type_name", model.TypeName)

		for _, unmanagedCatalogType := range unmanagedCatalogTypes {
			if model.TypeName == unmanagedCatalogType.TypeName {
				logger.Log("msg", "found unmanaged catalog type: skipping create")
				continue createCatalogType
			}
		}

		for _, existingCatalogType := range existingCatalogTypes {
			if model.TypeName == existingCatalogType.TypeName {
				level.Debug(logger).Log("catalog type already exists")
				continue createCatalogType
			}
		}

		var owningTeamIDs *[]string
		if model.OwningTeamIDs != nil {
			owningTeamIDs = lo.ToPtr(model.OwningTeamIDs)
		}

		var createdCatalogType client.CatalogTypeV3
		if opt.DryRun {
			logger.Log("msg", "catalog type does not already exist, simulating create for --dry-run")

			color := client.CatalogTypeV3Color("")
			if model.Color != nil {
				color = client.CatalogTypeV3Color(*model.Color)
			}
			icon := client.CatalogTypeV3Icon("")
			if model.Icon != nil {
				icon = client.CatalogTypeV3Icon(*model.Icon)
			}

			createdCatalogType = client.CatalogTypeV3{
				Id:                  fmt.Sprintf("DRY-RUN-%s", model.TypeName),
				Name:                model.Name,
				Description:         model.Description,
				TypeName:            model.TypeName,
				Color:               color,
				Icon:                icon,
				OwningTeamIds:       owningTeamIDs,
				UseNameAsIdentifier: model.UseNameAsIdentifier,
				SourceRepoUrl:       &opt.SourceRepoUrl,
			}
		} else {
			logger.Log("msg", "catalog type does not already exist, creating")
			categories := lo.Map(model.Categories, func(category string, _ int) client.CatalogCreateTypePayloadV3Categories {
				return client.CatalogCreateTypePayloadV3Categories(category)
			})
			var color *client.CatalogCreateTypePayloadV3Color
			if model.Color != nil {
				val := client.CatalogCreateTypePayloadV3Color(*model.Color)
				color = &val
			}
			var icon *client.CatalogCreateTypePayloadV3Icon
			if model.Icon != nil {
				val := client.CatalogCreateTypePayloadV3Icon(*model.Icon)
				icon = &val
			}

			result, err := cl.CatalogV3CreateTypeWithResponse(ctx, client.CatalogCreateTypePayloadV3{
				Name:                model.Name,
				Description:         model.Description,
				Ranked:              &model.Ranked,
				TypeName:            lo.ToPtr(model.TypeName),
				Categories:          lo.ToPtr(categories),
				Annotations:         lo.ToPtr(getAnnotations(cfg.SyncID)),
				Color:               color,
				Icon:                icon,
				OwningTeamIds:       owningTeamIDs,
				UseNameAsIdentifier: lo.ToPtr(model.UseNameAsIdentifier),
				SourceRepoUrl:       &opt.SourceRepoUrl,
			})
			if err != nil {
				return errors.Wrap(err, fmt.Sprintf("creating catalog type with name %s", model.TypeName))
			}

			createdCatalogType = result.JSON201.CatalogType
			logger.Log("msg", "created catalog type", "catalog_type_id", createdCatalogType.Id)
		}

		existingCatalogTypes = append(existingCatalogTypes, createdCatalogType)
		OUT("  ✔ %s (id=%s)", model.TypeName, createdCatalogType.Id)
	}

	// Prepare a lookup of catalog type by the output name for subsequent pipeline steps.
	catalogTypesByOutput := map[string]*client.CatalogTypeV3{}
	for _, model := range cfg.AllOutputTypes() {
		var catalogType *client.CatalogTypeV3
		for _, existingCatalogType := range existingCatalogTypes {
			if model.TypeName == existingCatalogType.TypeName {
				catalogType = &existingCatalogType
				break
			}
		}
		for _, unmanagedCatalogType := range unmanagedCatalogTypes {
			if model.TypeName == unmanagedCatalogType.TypeName {
				catalogType = &unmanagedCatalogType
				break
			}
		}

		if catalogType == nil {
			return fmt.Errorf("could not find catalog type for model '%s', this is a bug in the importer", model.TypeName)
		}

		catalogTypesByOutput[model.TypeName] = catalogType
	}

	OUT("\n↻ Syncing catalog type schemas...")
	if opt.DryRun {
		for _, model := range cfg.AllOutputTypes() {
			catalogType := catalogTypesByOutput[model.TypeName]

			var updatedCatalogType client.CatalogTypeV3
			logger.Log("msg", "dry-run active, which means we fake a response")
			updatedCatalogType = *catalogType // they start the same
			updatedCatalogType.UseNameAsIdentifier = model.UseNameAsIdentifier
			if model.Color != nil {
				updatedCatalogType.Color = client.CatalogTypeV3Color(*model.Color)
			}
			if model.Icon != nil {
				updatedCatalogType.Icon = client.CatalogTypeV3Icon(*model.Icon)
			}
			if model.OwningTeamIDs != nil {
				updatedCatalogType.OwningTeamIds = lo.ToPtr(model.OwningTeamIDs)
			}

			// Then we pretend like we've already updated the schema, which means we rebuild the
			// attributes.
			updatedCatalogType.Schema = client.CatalogTypeSchemaV3{
				Version:    updatedCatalogType.Schema.Version,
				Attributes: []client.CatalogTypeAttributeV3{},
			}
			for _, attr := range model.Attributes {
				var path *[]client.CatalogTypeAttributePathItemV3

				if attr.Path != nil {
					noPtrPath := *attr.Path
					newPath := lo.Map(noPtrPath, func(item client.CatalogTypeAttributePathItemPayloadV3, _ int) client.CatalogTypeAttributePathItemV3 {
						return client.CatalogTypeAttributePathItemV3{
							AttributeId: item.AttributeId,
						}
					})
					path = &newPath
				}

				updatedCatalogType.Categories = lo.Map(model.Categories, func(category string, _ int) client.CatalogTypeV3Categories {
					return client.CatalogTypeV3Categories(category)
				})

				updatedCatalogType.Schema.Attributes = append(updatedCatalogType.Schema.Attributes, client.CatalogTypeAttributeV3{
					Id:                *attr.Id,
					Name:              attr.Name,
					Type:              attr.Type,
					Array:             attr.Array,
					Mode:              client.CatalogTypeAttributeV3Mode(*attr.Mode),
					BacklinkAttribute: attr.BacklinkAttribute,
					Path:              path,
				})
			}
			OUT("  ✔ %s (id=%s)", model.TypeName, catalogType.Id)

			// We only have attribute names in the response for a path attribute, not the
			// request. To avoid erroneous diffs, we strip the attribute names from any
			// path attributes.
			catalogTypeToCompare := *catalogType
			for _, attr := range catalogType.Schema.Attributes {
				if attr.Path != nil {
					for i := range *attr.Path {
						(*attr.Path)[i].AttributeName = ""
					}
				}
			}

			DIFF("  ", catalogTypeToCompare, updatedCatalogType)
		}
	} else {
		// Update all the type schemas except for new derived attributes, which could reference
		// attributes that don't exist yet.
		catalogTypeVersions := map[string]int64{}
		for _, model := range cfg.AllOutputTypes() {
			catalogType := catalogTypesByOutput[model.TypeName]

			attributesWithoutNewDerived := []client.CatalogTypeAttributePayloadV3{}
			for _, attr := range model.Attributes {
				isBacklink := *attr.Mode == client.CatalogTypeAttributePayloadV3ModeBacklink
				isPath := *attr.Mode == client.CatalogTypeAttributePayloadV3ModePath
				if isBacklink || isPath {
					_, inCurrentSchema := lo.Find(catalogType.Schema.Attributes, func(existingAttr client.CatalogTypeAttributeV3) bool {
						return existingAttr.Id == *attr.Id
					})
					if inCurrentSchema {
						attributesWithoutNewDerived = append(attributesWithoutNewDerived, attr)
					}
				} else {
					attributesWithoutNewDerived = append(attributesWithoutNewDerived, attr)
				}
			}

			categories := lo.Map(model.Categories, func(category string, _ int) client.CatalogUpdateTypePayloadV3Categories {
				return client.CatalogUpdateTypePayloadV3Categories(category)
			})
			var color *client.CatalogUpdateTypePayloadV3Color
			if model.Color != nil {
				val := client.CatalogUpdateTypePayloadV3Color(*model.Color)
				color = &val
			}
			var icon *client.CatalogUpdateTypePayloadV3Icon
			if model.Icon != nil {
				val := client.CatalogUpdateTypePayloadV3Icon(*model.Icon)
				icon = &val
			}
			var owningTeamIDs *[]string
			if model.OwningTeamIDs != nil {
				owningTeamIDs = lo.ToPtr(model.OwningTeamIDs)
			}

			logger.Log("msg", "updating catalog type", "catalog_type_id", catalogType.Id)
			result, err := cl.CatalogV3UpdateTypeWithResponse(ctx, catalogType.Id, client.CatalogV3UpdateTypeJSONRequestBody{
				Name:                model.Name,
				Description:         model.Description,
				Ranked:              &model.Ranked,
				Categories:          lo.ToPtr(categories),
				Annotations:         lo.ToPtr(getAnnotations(cfg.SyncID)),
				Color:               color,
				Icon:                icon,
				OwningTeamIds:       owningTeamIDs,
				UseNameAsIdentifier: lo.ToPtr(model.UseNameAsIdentifier),
				SourceRepoUrl:       &opt.SourceRepoUrl,
			})
			if err != nil {
				return errors.Wrap(err, fmt.Sprintf("updating catalog type with name %s", model.TypeName))
			}

			version := result.JSON200.CatalogType.Schema.Version
			logger.Log("msg", "updating catalog type schema", "catalog_type_id", catalogType.Id, "version", version)
			schemaJSON, _ := json.Marshal(attributesWithoutNewDerived)
			level.Debug(logger).Log("msg", "updating catalog type schema", "catalog_type_id", catalogType.Id, "schema", schemaJSON)
			schema, err := cl.CatalogV3UpdateTypeSchemaWithResponse(ctx, catalogType.Id, client.CatalogV3UpdateTypeSchemaJSONRequestBody{
				Version:    version,
				Attributes: attributesWithoutNewDerived,
			})
			if err != nil {
				return errors.Wrap(err, "updating catalog type schema")
			}

			catalogTypeVersions[catalogType.Id] = schema.JSON200.CatalogType.Schema.Version

			OUT("  ✔ %s (id=%s)", model.TypeName, catalogType.Id)
		}

		// Then go through again and create any types that do have new derived attributes (backlinks or path)
		OUT("\n↻ Syncing derived attributes...")
		for _, model := range cfg.AllOutputTypes() {
			catalogType := catalogTypesByOutput[model.TypeName]

			hasNewDerived := false
			for _, attr := range model.Attributes {
				if attr.Mode != nil && (attr.BacklinkAttribute != nil || attr.Path != nil) {
					_, inCurrentSchema := lo.Find(catalogType.Schema.Attributes, func(existingAttr client.CatalogTypeAttributeV3) bool {
						return existingAttr.Id == *attr.Id
					})

					if !inCurrentSchema {
						hasNewDerived = true
					}
				}
			}

			if !hasNewDerived {
				continue
			}
			version := catalogTypeVersions[catalogType.Id]
			logger.Log("msg", "updating catalog type schema: creating derived attribute(s)", "catalog_type_id", catalogType.Id, "version", version)

			_, err = cl.CatalogV3UpdateTypeSchemaWithResponse(ctx, catalogType.Id, client.CatalogV3UpdateTypeSchemaJSONRequestBody{
				Version:    version,
				Attributes: model.Attributes,
			})
			if err != nil {
				return errors.Wrap(err, "updating catalog type schema")
			}

			OUT("  ✔ %s (id=%s)", model.TypeName, catalogType.Id)
		}
	}

	// List the existing entries of every type we're about to reconcile in the background,
	// while we load sources and reconcile the types before them. We start once the schemas
	// are synced, so we see entries as they are under the new schema.
	prefetchCtx, cancelPrefetch := context.WithCancel(ctx)
	defer cancelPrefetch()
	listLimiter := rate.NewLimiter(listEntriesPerSecond, 1)
	prefetchedEntries := reconcile.PrefetchEntries(prefetchCtx, logger,
		func(ctx context.Context, catalogTypeID string, pageSize int) (*client.CatalogTypeV3, []client.CatalogEntryV3, error) {
			return reconcile.GetEntries(ctx, cl, catalogTypeID, pageSize, listLimiter)
		},
		catalogTypesToReconcile(cfg, catalogTypesByOutput, syncedTypes), opt.CatalogEntriesAPIPageSize, maxConcurrentTypeListings)

	// Source entries that match no entry of a synced type don't stop the sync, but we fail
	// the run once everything else is done so they don't go unnoticed.
	unmatchedEntries := []error{}

	for _, pipeline := range cfg.Pipelines {
		OUT("\n↻ Syncing pipeline... (%s)", strings.Join(pipeline.TypeNames(), ", "))

		// Load entries from source
		sourcedEntries := []source.Entry{}
		{
			OUT("\n  ↻ Loading data from sources...")
			for _, source := range pipeline.Sources {

				sourceLabel := lo.Must(source.Backend()).String()

				sourceEntries, err := source.Load(ctx, logger)
				if err != nil {
					return errors.Wrap(err, fmt.Sprintf("loading entries from source: %s", sourceLabel))
				}

				sourcedBefore := len(sourcedEntries)
				for _, sourceEntry := range sourceEntries {
					parsedEntries, err := sourceEntry.Parse()
					if err != nil {
						sample := string(sourceEntry.Content)
						if len(sample) > opt.SampleLength {
							sample = sample[:opt.SampleLength]
						}
						logger.Log(
							"source", sourceEntry.Origin,
							"error", errors.Wrap(err, "parsing source entry"),
							"sample", sample,
						)
					}

					sourcedEntries = append(sourcedEntries, parsedEntries...)
				}

				OUT("    ✔ %s (found %d entries)", sourceLabel, len(sourcedEntries)-sourcedBefore)
			}
		}

		OUT("\n  ↻ Syncing entries...")
		for idx, outputType := range pipeline.Outputs {
			OUT("\n    ↻ %s", outputType.TypeName)

			// Filter source for each of the output types
			entries, err := output.Collect(ctx, logger, outputType, sourcedEntries, opt.JSTimeout)
			if err != nil {
				return errors.Wrap(err, fmt.Sprintf("outputs.%d (type_name='%s')", idx, outputType.TypeName))
			}
			OUT("      ✔ Building entries... (found %d entries matching filters)", len(entries))

			// Marshal entries using the JS expressions.
			entryModels, err := output.MarshalEntries(ctx, logger, outputType, entries, opt.JSTimeout)
			if err != nil {
				return errors.Wrap(err, fmt.Sprintf("outputs.%d (type_name='%s')", idx, outputType.TypeName))
			}

			// As a precaution, error if we think there are no entries for this output and we
			// haven't explicitly permitted deleting all entries.
			if len(entryModels) == 0 && !opt.AllowDeleteAll {
				return errors.New(fmt.Sprintf("outputs (type_name = '%s'): found 0 matching entries and would delete everything but --allow-delete-all not set", outputType.TypeName))
			}

			// This can be reused for both model and enum types.
			entriesClient := newEntriesClient(cl, existingCatalogTypes, opt.DryRun, prefetchedEntries.GetEntries)

			{
				logger.Log("msg", "reconciling catalog entries", "output", outputType.TypeName)
				catalogType := catalogTypesByOutput[outputType.TypeName]

				showProgress := !opt.DryRun && !opt.NoProgress
				err = reconcile.Entries(ctx, logger, entriesClient, outputType, catalogType, entryModels, newEntriesProgress(showProgress), opt.CatalogEntriesAPIPageSize)
				if err != nil {
					return errors.Wrap(err, fmt.Sprintf("outputs (type_name = '%s'): reconciling catalog entries", outputType.TypeName))
				}
			}

			// Process enum attributes, which require generating from the result of the parent
			// model's attribute.
			_, enumModels := output.MarshalType(outputType)
			for _, enumModel := range enumModels {
				// We've got an enum attribute, which means we need to sync the enum values.
				valueSet := map[string]bool{}
				for _, entry := range entryModels {
					value := entry.AttributeValues[enumModel.SourceAttribute.ID]
					if value.Value != nil {
						valueSet[*value.Value.Literal] = true
					}
					if value.ArrayValue != nil {
						for _, elementValue := range *value.ArrayValue {
							valueSet[*elementValue.Literal] = true
						}
					}
				}

				enumModels := []*output.CatalogEntryModel{}
				for value := range valueSet {
					enumModels = append(enumModels, &output.CatalogEntryModel{
						ExternalID:      value,
						Name:            value,
						Aliases:         []string{},
						AttributeValues: map[string]client.CatalogEngineParamBindingPayloadV3{},
					})
				}

				OUT("\n    ↻ %s (enum)", enumModel.TypeName)
				catalogType := catalogTypesByOutput[enumModel.TypeName]
				showProgress := !opt.DryRun && !opt.NoProgress
				err := reconcile.Entries(ctx, logger, entriesClient, outputType, catalogType, enumModels, newEntriesProgress(showProgress), opt.CatalogEntriesAPIPageSize)
				if err != nil {
					return errors.Wrap(err,
						fmt.Sprintf("outputs (type_name = '%s'): enum for attribute (id = '%s'): %s: reconciling catalog entries",
							outputType.TypeName, enumModel.SourceAttribute.ID, enumModel.TypeName))
				}
			}
		}

		for idx, syncedOutput := range pipeline.SyncedTypeOutputs {
			OUT("\n    ↻ %s (synced type)", syncedOutput.TypeName)
			resolved := syncedTypes[syncedOutput]
			wrap := func(err error, msg string) error {
				return errors.Wrap(err, fmt.Sprintf("synced_type_outputs.%d (type_name='%s'): %s", idx, syncedOutput.TypeName, msg))
			}

			entries, err := output.FilterEntries(ctx, logger, syncedOutput.Source.Filter, sourcedEntries, opt.JSTimeout)
			if err != nil {
				return wrap(err, "filtering entries")
			}
			OUT("      ✔ Building entries... (found %d entries matching filters)", len(entries))

			models, err := output.MarshalSyncedEntries(ctx, logger, syncedOutput, resolved.attributes, entries, opt.JSTimeout)
			if err != nil {
				return wrap(err, "building entries")
			}

			showProgress := !opt.DryRun && !opt.NoProgress
			unmatched, err := reconcile.SyncedEntries(ctx, logger, newEntriesClient(cl, existingCatalogTypes, opt.DryRun, prefetchedEntries.GetEntries),
				syncedOutput, resolved.catalogType, resolved.attributes, models, newEntriesProgress(showProgress), opt.CatalogEntriesAPIPageSize)
			for _, unmatchedErr := range unmatched {
				ALWAYS_OUT("      ✖ %s", unmatchedErr)
			}
			unmatchedEntries = append(unmatchedEntries, unmatched...)
			if err != nil {
				return wrap(err, "updating catalog entries")
			}
		}
	}

	if len(unmatchedEntries) > 0 {
		return errors.Errorf("%d source entries could not be written to a synced catalog type (listed above), everything else was synced", len(unmatchedEntries))
	}

	return nil
}

const (
	// The API allows 20 requests per second. Listing takes at most half of that, leaving the
	// rest for the types reconciling while we list.
	listEntriesPerSecond = 10
	// Each type's pages are listed one after another, so this also caps how many list
	// requests are in flight. It's below the client's 10 connections per host.
	maxConcurrentTypeListings = 4
)

// catalogTypesToReconcile returns the catalog types whose entries we'll reconcile, in the
// order we reconcile them. Types we're faking for a dry-run have no entries to list.
func catalogTypesToReconcile(cfg *config.Config, catalogTypesByOutput map[string]*client.CatalogTypeV3, syncedTypes map[*output.SyncedTypeOutput]syncedType) []*client.CatalogTypeV3 {
	catalogTypes := []*client.CatalogTypeV3{}
	for _, pipeline := range cfg.Pipelines {
		for _, outputType := range pipeline.Outputs {
			baseModel, enumModels := output.MarshalType(outputType)
			for _, model := range append([]*output.CatalogTypeModel{baseModel}, enumModels...) {
				catalogTypes = append(catalogTypes, catalogTypesByOutput[model.TypeName])
			}
		}
		for _, syncedOutput := range pipeline.SyncedTypeOutputs {
			catalogTypes = append(catalogTypes, syncedTypes[syncedOutput].catalogType)
		}
	}

	return lo.Reject(catalogTypes, func(catalogType *client.CatalogTypeV3, _ int) bool {
		return strings.HasPrefix(catalogType.Id, "DRY-RUN")
	})
}

type syncedType struct {
	catalogType *client.CatalogTypeV3
	attributes  []*output.Attribute
}

// resolveSyncedTypes finds the catalog type each synced type output writes to, and checks
// the output can write to it.
func resolveSyncedTypes(outputs []*output.SyncedTypeOutput, catalogTypes []client.CatalogTypeV3) (map[*output.SyncedTypeOutput]syncedType, error) {
	resolved := map[*output.SyncedTypeOutput]syncedType{}
	seen := map[string]bool{}
	for idx, syncedOutput := range outputs {
		fail := func(msg string, args ...any) error {
			return fmt.Errorf("synced_type_outputs (type_name = '%s'): %s", syncedOutput.TypeName, fmt.Sprintf(msg, args...))
		}

		// Two outputs writing to one type would each remove the other's custom aliases.
		if seen[syncedOutput.TypeName] {
			return nil, fail("more than one synced type output writes to this type: combine them into one")
		}
		seen[syncedOutput.TypeName] = true

		catalogType, found := lo.Find(catalogTypes, func(catalogType client.CatalogTypeV3) bool {
			return catalogType.TypeName == syncedOutput.TypeName
		})
		if !found {
			return nil, fail("no catalog type with this type name exists. Synced types only exist once their integration is connected: run `catalog-importer types` to list them")
		}
		if catalogType.IsEditable {
			return nil, fail("this catalog type isn't synced by incident.io, so you manage its entries directly: use outputs instead")
		}
		if syncedOutput.Source.CustomAliases != nil && !catalogType.SupportsCustomAliases {
			return nil, fail("entries of this type don't take custom aliases, as you edit their aliases elsewhere in incident.io: remove source.custom_aliases")
		}

		attributes, err := syncedOutput.ResolveAttributes(&catalogType)
		if err != nil {
			return nil, errors.Wrap(err, fmt.Sprintf("synced_type_outputs.%d", idx))
		}

		resolved[syncedOutput] = syncedType{
			catalogType: &catalogType,
			attributes:  attributes,
		}
	}

	return resolved, nil
}

// newEntriesClient will return a client that speaks to the real API if dry-run is false,
// or we'll create a no-op client that just outputs diffs. Either way, it lists existing
// entries with getEntries.
func newEntriesClient(cl *client.ClientWithResponses, existingCatalogTypes []client.CatalogTypeV3, dryRun bool, getEntries reconcile.GetEntriesFunc) reconcile.EntriesClient {
	if !dryRun {
		entriesClient := reconcile.EntriesClientFromClient(cl)
		entriesClient.GetEntries = getEntries
		return entriesClient
	}

	// Cache entries by ID for bulk update diff generation
	entriesByID := make(map[string]*client.CatalogEntryV3)

	return reconcile.EntriesClient{
		GetEntries: func(ctx context.Context, catalogTypeID string, pageSize int) (*client.CatalogTypeV3, []client.CatalogEntryV3, error) {
			// We're in dry-run and this catalog type is yet to be created. We can't ask the API
			// for the entries of a type that doesn't exist, so we return the type we faked from
			// the dry-run create and an empty list of entries.
			if strings.HasPrefix(catalogTypeID, "DRY-RUN") {
				for _, existingType := range existingCatalogTypes {
					if existingType.Id == catalogTypeID {
						return &existingType, []client.CatalogEntryV3{}, nil
					}
				}

				return nil, nil, fmt.Errorf("could not find dry-run faked catalog type with id='%s'", catalogTypeID)
			}

			// We're just a normal catalog type, use the real client.
			catalogType, entries, err := getEntries(ctx, catalogTypeID, pageSize)
			if err != nil {
				return nil, nil, err
			}

			// Cache entries for bulk update diff generation
			for i := range entries {
				entriesByID[entries[i].Id] = &entries[i]
			}

			return catalogType, entries, nil
		},
		Delete: func(ctx context.Context, entry *client.CatalogEntryV3) error {
			DIFF("      ", *entry, client.CatalogEntryV3{})
			return nil
		},
		Create: func(ctx context.Context, payload client.CatalogCreateEntryPayloadV3) (*client.CatalogEntryV3, error) {
			DIFF("      ", client.CatalogCreateEntryPayloadV3{}, payload)
			entry := &client.CatalogEntryV3{
				Id: fmt.Sprintf("DRY-RUN-%s", uuid.NewString()),
			}

			return entry, nil
		},
		BulkUpdate: func(ctx context.Context, catalogTypeID string, entries []client.PartialEntryPayloadV3, updateAttributes *[]string) error {
			for _, partialEntry := range entries {
				fmt.Println(color.New(color.FgYellow).Sprintf("    UPDATE: entry_id=%s", partialEntry.EntryId))

				// Find existing entry for comparison
				existingEntry, ok := entriesByID[partialEntry.EntryId]
				if !ok {
					fmt.Println(color.New(color.FgRed).Sprintf("      ERROR: could not find entry for diff"))
					continue
				}

				// Convert PartialEntryPayloadV3 to UpdatePayloadV3 for diff display
				payload := client.CatalogUpdateEntryPayloadV3{
					Name:            lo.FromPtrOr(partialEntry.Name, ""),
					Rank:            partialEntry.Rank,
					ExternalId:      partialEntry.ExternalId,
					Aliases:         partialEntry.Aliases,
					AttributeValues: partialEntry.AttributeValues,
				}

				// Build existing payload for comparison
				existingPayload := client.CatalogUpdateEntryPayloadV3{
					Aliases:         lo.ToPtr(existingEntry.Aliases),
					AttributeValues: map[string]client.CatalogEngineParamBindingPayloadV3{},
					ExternalId:      existingEntry.ExternalId,
					Name:            existingEntry.Name,
					Rank:            &existingEntry.Rank,
				}

				// Only diff the fields this update sends. Synced type outputs leave the name,
				// external ID, aliases and rank alone, and set custom aliases instead.
				if partialEntry.Name == nil {
					payload.Name = existingEntry.Name
				}
				if partialEntry.ExternalId == nil {
					existingPayload.ExternalId = nil
				}
				if partialEntry.Aliases == nil {
					existingPayload.Aliases = nil
				}
				if partialEntry.Rank == nil {
					existingPayload.Rank = nil
				}
				if partialEntry.CustomAliases != nil {
					payload.CustomAliases = partialEntry.CustomAliases
					existingPayload.CustomAliases = lo.ToPtr(existingEntry.CustomAliases)
				}
				for attrID, attr := range existingEntry.AttributeValues {
					result := client.CatalogEngineParamBindingPayloadV3{}
					if attr.Value != nil {
						result.Value = &client.CatalogEngineParamBindingValuePayloadV3{
							Literal: attr.Value.Literal,
						}
					}
					if attr.ArrayValue != nil && len(*attr.ArrayValue) > 0 {
						arrayValue := []client.CatalogEngineParamBindingValuePayloadV3{}
						for _, elementValue := range *attr.ArrayValue {
							arrayValue = append(arrayValue, client.CatalogEngineParamBindingValuePayloadV3{
								Literal: elementValue.Literal,
							})
						}
						result.ArrayValue = &arrayValue
					}
					existingPayload.AttributeValues[attrID] = result
				}

				// Filter payloads to only show updated attributes
				if updateAttributes != nil {
					allowed := lo.SliceToMap(*updateAttributes, func(id string) (string, bool) {
						return id, true
					})

					filterAttrs := func(attrs map[string]client.CatalogEngineParamBindingPayloadV3) {
						for attrID := range attrs {
							if !allowed[attrID] {
								delete(attrs, attrID)
							}
						}
					}

					filterAttrs(payload.AttributeValues)
					filterAttrs(existingPayload.AttributeValues)
				}

				DIFF("      ", existingPayload, payload)
			}
			return nil
		},
	}
}

// newEntriesProgress creates hooks to render progress into the terminal while reconciling
// catalog entries.
func newEntriesProgress(showBars bool) *reconcile.EntriesProgress {
	// `--quiet` suppresses all progress bars.
	if lo.FromPtr(quiet) {
		showBars = false
	}

	var (
		deleteBar *progressbar.ProgressBar
		createBar *progressbar.ProgressBar
		updateBar *progressbar.ProgressBar
	)
	return &reconcile.EntriesProgress{
		OnDeleteStart: func(total int) {
			if total == 0 {
				OUT("      ✔ No entries to delete")
			} else {
				OUT("      ✔ Deleting unmanaged entries... (found %d entries in catalog not in source)", total)
				if showBars {
					deleteBar = newProgressBar(int64(total),
						progressbar.OptionSetDescription(`        `),
					)
				}
			}
		},
		OnDeleteProgress: func() {
			if deleteBar != nil {
				deleteBar.Add(1)
			}
		},
		OnCreateStart: func(total int) {
			if total == 0 {
				OUT("      ✔ No new entries to create")
			} else {
				OUT("      ✔ Creating new entries in catalog... (%d entries to create)", total)
				if showBars {
					createBar = newProgressBar(int64(total),
						progressbar.OptionSetDescription(`        `),
					)
				}
			}
		},
		OnCreateProgress: func() {
			if createBar != nil {
				createBar.Add(1)
			}
		},
		OnUpdateStart: func(total int) {
			if total == 0 {
				OUT("      ✔ No existing entries to update")
			} else {
				OUT("      ✔ Updating existing entries in catalog... (%d entries to update)", total)
				if showBars {
					updateBar = newProgressBar(int64(total),
						progressbar.OptionSetDescription(`        `),
					)
				}
			}
		},
		OnUpdateProgress: func() {
			if updateBar != nil {
				updateBar.Add(1)
			}
		},
	}
}

var (
	AnnotationSyncID     = "incident.io/catalog-importer/sync-id"
	AnnotationLastSyncAt = "incident.io/catalog-importer/last-sync-at"
	AnnotationVersion    = "incident.io/catalog-importer/version"
)

func getAnnotations(syncID string) map[string]string {
	return map[string]string{
		AnnotationSyncID:     syncID,
		AnnotationLastSyncAt: time.Now().Format(time.RFC3339),
		AnnotationVersion:    Version(),
	}
}

func newProgressBar(total int64, opts ...progressbar.Option) *progressbar.ProgressBar {
	return progressbar.NewOptions64(
		total,
		append([]progressbar.Option{
			progressbar.OptionSetWriter(os.Stderr),
			progressbar.OptionSetWidth(40),
			progressbar.OptionThrottle(65 * time.Millisecond),
			progressbar.OptionShowCount(),
			progressbar.OptionShowIts(),
			progressbar.OptionOnCompletion(func() {
				fmt.Fprint(os.Stderr, "\n")
			}),
			progressbar.OptionSpinnerType(14),
			progressbar.OptionSetRenderBlankState(true),
		}, opts...,
		)...,
	)
}
