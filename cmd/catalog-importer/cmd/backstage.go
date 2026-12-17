package cmd

import (
	"context"
	"encoding/json"

	"github.com/alecthomas/kingpin/v2"
	kitlog "github.com/go-kit/kit/log"
	"github.com/incident-io/catalog-importer/v2/config"
	"github.com/incident-io/catalog-importer/v2/docs"
	"github.com/incident-io/catalog-importer/v2/expr"
	"github.com/incident-io/catalog-importer/v2/source"
	"github.com/pkg/errors"
)

type BackstageOptions struct {
	APIEndpoint       string
	APIKey            string
	BackstageEndpoint string
	BackstageToken    string
	BackstageSignJWT  bool
	BackstageFilter   string
	BackstagePageSize int
	BackstageParallel bool
	BackstageStream   bool

	BackstageCompression bool
	DryRun               bool
}

func (opt *BackstageOptions) Bind(cmd *kingpin.CmdClause) *BackstageOptions {
	cmd.Flag("api-endpoint", "Endpoint of the incident.io API").
		Default("https://api.incident.io").
		Envar("INCIDENT_ENDPOINT").
		StringVar(&opt.APIEndpoint)
	cmd.Flag("api-key", "API key for incident.io").
		Envar("INCIDENT_API_KEY").
		StringVar(&opt.APIKey)
	cmd.Flag("backstage-endpoint", "Endpoint of the Backstage entries API").
		Default("http://localhost:7007/api/catalog/entities/by-query").
		Envar("BACKSTAGE_ENDPOINT").
		StringVar(&opt.BackstageEndpoint)
	cmd.Flag("backstage-token", "Token of the Backstage entries API. Optional").
		Default("").
		Envar("BACKSTAGE_TOKEN").
		StringVar(&opt.BackstageToken)
	cmd.Flag("backstage-sign-jwt", "Whether to sign the provided Backstage token into a JWT. Defaults to true").
		Default("true").
		Envar("BACKSTAGE_SIGN_JWT").
		BoolVar(&opt.BackstageSignJWT)
	cmd.Flag("backstage-filter", "Backstage API filter for the entities to fetch. Defaults to the kinds in the Backstage template's kinds.libsonnet").
		Envar("BACKSTAGE_FILTER").
		StringVar(&opt.BackstageFilter)
	cmd.Flag("backstage-page-size", "How many entities to fetch from Backstage per request. Defaults to 100. A larger value loads a large catalog in fewer requests").
		Envar("BACKSTAGE_PAGE_SIZE").
		IntVar(&opt.BackstagePageSize)
	cmd.Flag("backstage-parallel-kinds", "Load each Backstage kind as its own query, at the same time. Faster for a large catalog, but puts more load on Backstage").
		Envar("BACKSTAGE_PARALLEL_KINDS").
		Default("false").
		BoolVar(&opt.BackstageParallel)
	cmd.Flag("backstage-stream", "Load all Backstage entities in one streamed request to /api/catalog/entities. Faster for a large catalog").
		Envar("BACKSTAGE_STREAM").
		Default("false").
		BoolVar(&opt.BackstageStream)
	cmd.Flag("backstage-compression", "Let Backstage compress its responses. Turn it off (--no-backstage-compression) when the network to Backstage is fast: the Backstage server then answers faster").
		Envar("BACKSTAGE_COMPRESSION").
		Default("true").
		BoolVar(&opt.BackstageCompression)
	cmd.Flag("dry-run", "Only calculate the changes needed and print the diff, don't actually make changes").
		Default("false").
		BoolVar(&opt.DryRun)

	return opt
}

func (opt *BackstageOptions) Run(ctx context.Context, logger kitlog.Logger) error {
	data, err := docs.EvaluateJsonnet("backstage", "importer.jsonnet")
	if err != nil {
		return err
	}

	var cfg config.Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return errors.Wrap(err, "parsing Backstage config")
	}

	// Only fetch the kinds the template imports, unless told otherwise. Large catalogs
	// can hold far more entities of other kinds than of these.
	filter := opt.BackstageFilter
	if filter == "" {
		kindsData, err := docs.EvaluateJsonnet("backstage", "kinds.libsonnet")
		if err != nil {
			return errors.Wrap(err, "evaluating Backstage kinds")
		}

		var kinds struct {
			Filter string `json:"filter"`
		}
		if err := json.Unmarshal(kindsData, &kinds); err != nil {
			return errors.Wrap(err, "parsing Backstage kinds")
		}
		filter = kinds.Filter
	}

	// Find the local file pipeline and change the source to point at Backstage.
	for _, pipeline := range cfg.Pipelines {
		if len(pipeline.Sources) > 0 && pipeline.Sources[0].Local != nil {
			pipeline.Sources = []*source.Source{
				{
					Backstage: &source.SourceBackstage{
						Endpoint: source.Credential(opt.BackstageEndpoint),
						Token:    source.Credential(opt.BackstageToken),
						SignJWT:  &opt.BackstageSignJWT,
						Filter:   filter,
						PageSize: opt.BackstagePageSize,

						ParallelKinds: opt.BackstageParallel,
						Stream:        opt.BackstageStream,
						Compression:   &opt.BackstageCompression,
					},
				},
			}
		}
	}

	// Kingpin only applies the sync command's flag defaults when sync is the command
	// being run, so fill in the ones a sync can't run without.
	syncOpt := *syncOptions
	if syncOpt.JSTimeout == 0 {
		syncOpt.JSTimeout = expr.DefaultJSTimeout
	}
	if syncOpt.CatalogEntriesAPIPageSize == 0 {
		syncOpt.CatalogEntriesAPIPageSize = 250
	}
	syncOpt.APIEndpoint = opt.APIEndpoint
	syncOpt.APIKey = opt.APIKey
	syncOpt.AllowDeleteAll = true
	syncOpt.DryRun = opt.DryRun

	if err := syncOpt.Run(ctx, logger, &cfg); err != nil {
		return errors.Wrap(err, "running sync")
	}

	return nil
}
