# Files

This template creates a catalog with basic types like Feature, Integration and
Team, intended to sync catalog data from JSON/YAML/Jsonnet files.

It uses an example from the incident.io team where we sync three catalog types:

- Feature, for all product features.
- Integration, all third-party product integrations.
- Team, list all Product Development teams.

The `catalog.jsonnet` file contains all the catalog data, and `importer.jsonnet`
defines pipelines and is what the `sync` command should be run with.

Out the box, this will sync catalog types for:

![Backstage catalog types created by this config](dashboard.png)

See documentation on how to use the importer at:

- https://github.com/incident-io/catalog-importer/tree/master/docs

Otherwise get started below.

## Getting started

### 1. Install the catalog-importer:

```console
brew tap incident-io/homebrew-taps
brew install catalog-importer
```

### 2. Create an API key

Create an API key from https://app.incident.io/settings/api-keys with the
following scopes:

- View catalog types and entries
- Manage catalog types and edit catalog data

Then set that token as your `INCIDENT_API_KEY` environment variable.

### 3. Sync

Now you can run a sync to import your data into the incident catalog.

```console
$ export INCIDENT_API_KEY="<token-from-above>"
$ catalog-importer sync --config importer.jsonnet --allow-delete-all

✔ Loaded config (3 pipelines, 3 sources, 3 outputs)
✔ Connected to incident.io API (https://api.incident.io/)
✔ Found 29 catalog types, with 0 that match our sync ID (backstage)

...
```

This will load the data from `catalog.jsonnet` into your incident.io catalog.

### 4. Use your real data

Now you've loaded the sample data into your catalog, you can begin filling your
data into the `catalog.jsonnet` and modifiying the type attributes and schema in
`importer.jsonnet`.

## Upgrade from an earlier version

The example used to have one escalation path per team, in an attribute with the
ID `escalation_path`. It now has a list, in `escalation_paths`, which matches
the Team type that incident.io creates for organisations with On-call.

If you've already filled in the old attribute, or chosen it as your team type's
escalation paths attribute, keep it: in `importer.jsonnet`, set the attribute's
`id` back to `escalation_path`, set `name` back to `Escalation path`, and remove
`array: true`. Otherwise the next sync removes the old attribute and its values.

Any questions, get in touch with support@incident.io.
