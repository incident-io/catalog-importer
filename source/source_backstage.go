package source

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	kitlog "github.com/go-kit/kit/log"
	"github.com/go-kit/kit/log/level"
	"github.com/go-ozzo/ozzo-validation/is"
	validation "github.com/go-ozzo/ozzo-validation/v4"
	"github.com/golang-jwt/jwt/v5"
	"github.com/pkg/errors"
	"golang.org/x/sync/errgroup"
)

type SourceBackstage struct {
	Endpoint Credential `json:"endpoint"` // https://backstage.company.io/api/catalog/entities/by-query
	Token    Credential `json:"token"`
	SignJWT  *bool      `json:"sign_jwt"`
	Header   string     `json:"header"`
	PageSize int        `json:"page_size"`
	Filter   string     `json:"filter"`

	// ParallelKinds loads each kind that the filter names as its own query, at the same
	// time. It is off by default, because it puts more load on the Backstage instance and
	// returns the entries grouped by kind.
	ParallelKinds bool `json:"parallel_kinds"`

	// Stream loads all matching entities in one request to GET /api/catalog/entities,
	// which Backstage answers as one JSON array that it writes as it reads its database.
	// A large catalog loads faster this way than through one request for each page.
	Stream bool `json:"stream"`

	// Compression says if Backstage may compress its responses. It is on by default.
	// Compression makes a response about 10 times smaller on the network, but a Backstage
	// server spends more time on it than on the response itself. Turn it off when the
	// network between the importer and Backstage is fast.
	Compression *bool `json:"compression"`

	// Headers are sent as-is with every request, for when Backstage sits behind a proxy
	// or gateway that wants its own credentials.
	Headers map[string]Credential `json:"headers"`
}

func (s SourceBackstage) Validate() error {
	return validation.ValidateStruct(&s,
		validation.Field(&s.Endpoint,
			validation.Required.Error("must provide an endpoint for fetching Backstage entries"),
			is.URL,
		),
	)
}

func (s SourceBackstage) String() string {
	return fmt.Sprintf("backstage (endpoint=%s)", s.Endpoint)
}

func (s SourceBackstage) Load(ctx context.Context, logger kitlog.Logger, client *http.Client) ([]*SourceEntry, error) {
	token, err := s.getToken()
	if err != nil {
		return nil, errors.Wrap(err, "getting Backstage token")
	}

	endpointURL, err := url.Parse(string(s.Endpoint))
	if err != nil {
		return nil, errors.Wrap(err, "parsing Backstage URL")
	}

	if s.Stream {
		start := time.Now()
		entries, err := s.streamEntries(ctx, client, token, endpointURL)
		if err == nil {
			level.Debug(logger).Log("msg", "loaded Backstage entities",
				"entities", len(entries), "duration", time.Since(start).String(), "stream", true)
		}

		return entries, err
	}

	if strings.HasSuffix(endpointURL.Path, "/api/catalog/entities") {
		logger.Log(
			"msg",
			"Deprecated: The Backstage API endpoint '/api/catalog/entities' is deprecated. Use '/api/catalog/entities/by-query' instead.",
		)
		return s.fetchEntries(ctx, client, token)
	}

	if strings.HasSuffix(endpointURL.Path, "/api/catalog/entities/by-query") {
		start := time.Now()
		entries, err := s.fetchEntriesByQuery(ctx, logger, client, token)
		if err == nil {
			level.Debug(logger).Log("msg", "loaded Backstage entities",
				"entities", len(entries), "duration", time.Since(start).String(), "parallel_kinds", s.ParallelKinds)
		}

		return entries, err
	}

	return nil, errors.New("Backstage endpoint must have path of '/api/catalog/entities' or '/api/catalog/entities/by-query'")
}

// defaultPageSize is how many entities we ask Backstage for in each request. We page one
// request at a time, so a large catalog loads faster with a larger page_size: 100,000
// entities take 1,000 requests at this default.
const defaultPageSize = 100

// doRequest issues a single GET against the Backstage endpoint and decodes the JSON
// response into out.
//
// This lives in its own function so that the deferred body close is scoped to a single
// request: the callers page in a loop, and a defer inside that loop would hold every
// response open until the whole loop finished.
//
// Closing the body is what lets the connection be returned to the pool for the next
// page. It matters most on the paths that return without reading the body, such as a
// non-200 response.
func (s SourceBackstage) doRequest(ctx context.Context, client *http.Client, token string, query url.Values, out any) error {
	return s.get(ctx, client, token, string(s.Endpoint)+"?"+query.Encode(), func(body io.Reader) error {
		return errors.Wrap(json.NewDecoder(body).Decode(out), "parsing Backstage entries")
	})
}

// get issues a single GET against Backstage and gives the body of a 200 response to read.
func (s SourceBackstage) get(ctx context.Context, client *http.Client, token, requestURL string, read func(body io.Reader) error) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL, nil)
	if err != nil {
		return errors.Wrap(err, "building Backstage URL")
	}

	if token != "" {
		header := s.Header
		if header == "" {
			header = "Authorization"
		}

		req.Header.Add(header, fmt.Sprintf("Bearer %s", token))
	}

	if s.Compression != nil && !*s.Compression {
		// Go's HTTP client asks for gzip unless the request names an encoding.
		req.Header.Set("Accept-Encoding", "identity")
	}

	for name, value := range s.Headers {
		req.Header.Set(name, string(value))
	}

	resp, err := client.Do(req)
	if err != nil {
		return errors.Wrap(err, "fetching Backstage entries")
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return errors.Wrap(
			fmt.Errorf("received error from Backstage: %s", resp.Status),
			"fetching Backstage entries")
	}

	return read(resp.Body)
}

// streamEntries loads all matching entities in one request.
//
// GET /entities without limit or offset is the only form that Backstage streams: it reads
// its database in batches and writes each one to the response. With either parameter it
// builds the whole response in memory first. Backstage versions that don't stream answer
// with the same JSON array, so this works against them too.
//
// We decode one entity at a time so that we never hold the raw response as well as the
// entries.
//
// https://backstage.io/docs/features/software-catalog/software-catalog-api/#get-entities
func (s SourceBackstage) streamEntries(ctx context.Context, client *http.Client, token string, endpointURL *url.URL) ([]*SourceEntry, error) {
	// The endpoint can be either of the two we accept: the stream is always at /entities.
	streamURL := *endpointURL
	streamURL.Path = strings.TrimSuffix(streamURL.Path, "/by-query")
	if !strings.HasSuffix(streamURL.Path, "/api/catalog/entities") {
		return nil, errors.New("Backstage endpoint must have path of '/api/catalog/entities' or '/api/catalog/entities/by-query'")
	}

	query := url.Values{}
	if s.Filter != "" {
		query.Set("filter", s.Filter)
	}
	streamURL.RawQuery = query.Encode()

	entries := []*SourceEntry{}
	err := s.get(ctx, client, token, streamURL.String(), func(body io.Reader) error {
		decoder := json.NewDecoder(body)

		if opening, err := decoder.Token(); err != nil {
			return errors.Wrap(err, "parsing Backstage entries")
		} else if opening != json.Delim('[') {
			return errors.New("parsing Backstage entries: expected a JSON array of entities")
		}

		for decoder.More() {
			var entity json.RawMessage
			if err := decoder.Decode(&entity); err != nil {
				// A response that ends early is not valid JSON, so a connection that drops in
				// the middle of the stream fails here and never gives a partial catalog.
				return errors.Wrap(err, fmt.Sprintf("parsing Backstage entries after %d entities", len(entries)))
			}

			entries = append(entries, &SourceEntry{
				Origin:  s.String(),
				Content: entity,
			})
		}

		// More returns false at the end of the array and also when the response ends early,
		// so read the closing bracket to tell them apart.
		if _, err := decoder.Token(); err != nil {
			return errors.Wrap(err, fmt.Sprintf("parsing Backstage entries after %d entities", len(entries)))
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	return entries, nil
}

// https://backstage.io/docs/features/software-catalog/software-catalog-api/#get-entities
func (s SourceBackstage) fetchEntries(ctx context.Context, client *http.Client, token string) ([]*SourceEntry, error) {
	var (
		limit  = defaultPageSize
		offset = 0
	)

	if s.PageSize != 0 {
		limit = s.PageSize
	}

	entries := []*SourceEntry{}
	for {
		query := url.Values{}
		query.Set("limit", strconv.Itoa(limit))
		query.Set("offset", strconv.Itoa(offset))

		if s.Filter != "" {
			query.Set("filter", s.Filter)
		}

		page := []json.RawMessage{}
		if err := s.doRequest(ctx, client, token, query, &page); err != nil {
			return nil, err
		}

		if len(page) == 0 {
			return entries, nil
		}

		for idx := range page {
			entries = append(entries, &SourceEntry{
				Origin:  s.String(),
				Content: page[idx],
			})
		}

		offset += len(page)
	}
}

type getEntitiesByQueryResponse struct {
	Items      []json.RawMessage `json:"items"`
	TotalItems int               `json:"totalItems"`
	PageInfo   struct {
		NextCursor string `json:"nextCursor"`
	} `json:"pageInfo"`
}

// maxKindStreams is how many kinds we page through at the same time. Each stream is one
// request at a time, so this is also the most requests Backstage has from us at once.
const maxKindStreams = 6

// splitFilterByKind splits a Backstage filter that matches more than one kind into one
// filter for each kind, which together match the same entities. An entity has one kind,
// so no entity matches two of the filters.
//
// It relies on the Backstage filter rules: conditions are comma-separated, a key that
// repeats matches any of its values, and different keys must all match.
func splitFilterByKind(filter string) []string {
	var (
		kinds  []string
		others []string
		seen   = map[string]bool{}
	)
	for _, condition := range strings.Split(filter, ",") {
		key, value, hasValue := strings.Cut(condition, "=")
		if !hasValue || !strings.EqualFold(strings.TrimSpace(key), "kind") {
			others = append(others, condition)
			continue
		}

		// Backstage matches values without regard to case.
		kind := strings.ToLower(strings.TrimSpace(value))
		if !seen[kind] {
			seen[kind] = true
			kinds = append(kinds, condition)
		}
	}
	if len(kinds) < 2 {
		return []string{filter}
	}

	filters := make([]string, 0, len(kinds))
	for _, kind := range kinds {
		filters = append(filters, strings.Join(append([]string{kind}, others...), ","))
	}

	return filters
}

// fetchEntriesByQuery pages through the entities that match the filter. Backstage gives
// the cursor of a page only in the page before it, so one query can't load in parallel.
// With ParallelKinds, when the filter names several kinds, we instead load each kind as its
// own query, at the same time, and return the kinds in the order the filter names them.
//
// https://backstage.io/docs/features/software-catalog/software-catalog-api/#get-entitiesby-query
func (s SourceBackstage) fetchEntriesByQuery(ctx context.Context, logger kitlog.Logger, client *http.Client, token string) ([]*SourceEntry, error) {
	filters := []string{s.Filter}
	if s.ParallelKinds {
		filters = splitFilterByKind(s.Filter)
	}
	results := make([][]*SourceEntry, len(filters))

	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(maxKindStreams)
	for idx, filter := range filters {
		g.Go(func() error {
			var err error
			results[idx], err = s.fetchEntriesByQueryFilter(ctx, logger, client, token, filter)
			return err
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}

	entries := []*SourceEntry{}
	for _, result := range results {
		entries = append(entries, result...)
	}

	return entries, nil
}

func (s SourceBackstage) fetchEntriesByQueryFilter(ctx context.Context, logger kitlog.Logger, client *http.Client, token, filter string) ([]*SourceEntry, error) {
	var (
		limit  = defaultPageSize
		cursor = ""
	)

	if s.PageSize != 0 {
		limit = s.PageSize
	}

	entries := []*SourceEntry{}
	for {
		query := url.Values{}
		query.Set("limit", strconv.Itoa(limit))
		if cursor != "" {
			query.Set("cursor", cursor)
		}

		if filter != "" {
			query.Set("filter", filter)
		}

		page := getEntitiesByQueryResponse{}
		start := time.Now()
		if err := s.doRequest(ctx, client, token, query, &page); err != nil {
			return nil, err
		}

		// Shows where the time of a slow load goes: the duration covers the request, the
		// response and the decode of one page.
		level.Debug(logger).Log("msg", "fetched Backstage page",
			"filter", filter, "limit", limit, "entities", len(page.Items), "duration", time.Since(start).String())

		if len(page.Items) == 0 {
			return entries, nil
		}

		for _, item := range page.Items {
			entries = append(entries, &SourceEntry{
				Origin:  s.String(),
				Content: item,
			})
		}

		if page.PageInfo.NextCursor == "" {
			return entries, nil
		}
		cursor = page.PageInfo.NextCursor
	}
}

func (s SourceBackstage) getToken() (string, error) {
	if s.Token == "" {
		// it's valid to not provide a token, in which case we just return an empty string
		return "", nil
	}

	// If not provided or explicitly enabled, sign the token into a JWT and use that as
	// the Authorization header.
	if s.SignJWT == nil || *s.SignJWT {
		return s.getJWT()
	}

	// Otherwise if someone has told us not to, don't sign the token and use it as-is.
	return string(s.Token), nil
}

// getJWT applies the rules from the Backstage docs to generate a JWT that is valid for
// external Backstage authentication.
//
// https://backstage.io/docs/auth/service-to-service-auth/#usage-in-external-callers
func (s SourceBackstage) getJWT() (string, error) {
	token := jwt.New(jwt.SigningMethodHS256)
	token.Claims = jwt.MapClaims{
		"sub": "backstage-server",
		"exp": time.Now().Add(time.Hour).Unix(),
	}
	secret, err := base64.StdEncoding.DecodeString(string(s.Token))
	if err != nil {
		return "", errors.Wrap(err, "supplied backstage token must be a base64 string")
	}

	return token.SignedString(secret)
}
