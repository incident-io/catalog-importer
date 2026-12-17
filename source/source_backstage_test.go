package source_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"sync/atomic"

	kitlog "github.com/go-kit/kit/log"
	"github.com/hashicorp/go-cleanhttp"
	"github.com/incident-io/catalog-importer/v2/source"
	"github.com/jarcoal/httpmock"
	"github.com/samber/lo"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("SourceBackstage", func() {
	var (
		ctx    context.Context
		logger kitlog.Logger
	)

	BeforeEach(func() {
		ctx = context.Background()
		logger = kitlog.NewLogfmtLogger(kitlog.NewSyncWriter(os.Stderr))
	})

	var (
		s      source.SourceBackstage
		client *http.Client
		mock   *httpmock.MockTransport
	)
	Context("using /api/catalog/entities", func() {
		BeforeEach(func() {
			s = source.SourceBackstage{
				Endpoint: "https://example.com/api/catalog/entities",
			}

			client = cleanhttp.DefaultClient()
			mock = httpmock.NewMockTransport()
			client.Transport = mock
		})

		Describe("Load", func() {
			var backstageRequest *http.Request

			BeforeEach(func() {
				mock.RegisterResponder(
					http.MethodGet,
					"https://example.com/api/catalog/entities",
					func(req *http.Request) (*http.Response, error) {
						backstageRequest = req
						resp, err := httpmock.NewJsonResponse(http.StatusOK, []map[string]any{})
						Expect(err).To(Succeed())
						return resp, nil
					},
				)
			})

			JustBeforeEach(func() {
				_, err := s.Load(ctx, logger, client)
				Expect(err).NotTo(HaveOccurred())
				Expect(backstageRequest).NotTo(BeNil())
			})

			Context("page size", func() {
				When("no page size is specified", func() {
					It("uses the default page size", func() {
						Expect(backstageRequest.URL.Query().Get("limit")).To(Equal("100"))
					})
				})

				When("the page size is overridden", func() {
					BeforeEach(func() {
						s.PageSize = 30
					})

					It("uses the default page size", func() {
						Expect(backstageRequest.URL.Query().Get("limit")).To(Equal("30"))
					})
				})
			})

			Context("filter", func() {
				When("no filter is specified", func() {
					It("uses the default page size", func() {
						Expect(backstageRequest.URL.Query().Has("filter")).To(BeFalse())
					})
				})

				When("a filter is specified", func() {
					BeforeEach(func() {
						s.Filter = "kind=user,metadata.namespace=default"
					})

					It("is included in the request", func() {
						Expect(backstageRequest.URL.Query().Get("filter")).To(Equal("kind=user,metadata.namespace=default"))
					})
				})
			})
		})
	})
	Context("using /api/catalog/entities/by-query", func() {
		BeforeEach(func() {
			s = source.SourceBackstage{
				Endpoint: "https://example.com/api/catalog/entities/by-query",
			}

			client = cleanhttp.DefaultClient()
			mock = httpmock.NewMockTransport()
			client.Transport = mock
		})

		Describe("Load", func() {
			var backstageRequest *http.Request

			BeforeEach(func() {
				mock.RegisterResponder(
					http.MethodGet,
					"https://example.com/api/catalog/entities/by-query",
					func(req *http.Request) (*http.Response, error) {
						backstageRequest = req
						resp, err := httpmock.NewJsonResponse(http.StatusOK, map[string]any{"items": []any{
							json.RawMessage(`{"kind":"Component","metadata":{"name":"test"}}`),
						}})
						Expect(err).To(Succeed())
						return resp, nil
					},
				)
			})

			var sourceEntries []*source.SourceEntry

			JustBeforeEach(func() {
				var err error
				sourceEntries, err = s.Load(ctx, logger, client)
				Expect(err).NotTo(HaveOccurred())
				Expect(backstageRequest).NotTo(BeNil())
			})

			It("returns the entries", func() {
				Expect(sourceEntries).To(HaveLen(1))
				Expect(sourceEntries[0].Origin).To(Equal("backstage (endpoint=https://example.com/api/catalog/entities/by-query)"))
				Expect(sourceEntries[0].Content).To(MatchJSON(`{"kind":"Component","metadata":{"name":"test"}}`))
			})

			Context("page size", func() {
				When("no page size is specified", func() {
					It("uses the default page size", func() {
						Expect(backstageRequest.URL.Query().Get("limit")).To(Equal("100"))
					})
				})

				When("the page size is overridden", func() {
					BeforeEach(func() {
						s.PageSize = 30
					})

					It("uses the default page size", func() {
						Expect(backstageRequest.URL.Query().Get("limit")).To(Equal("30"))
					})
				})
			})

			Context("filter", func() {
				When("no filter is specified", func() {
					It("uses the default page size", func() {
						Expect(backstageRequest.URL.Query().Has("filter")).To(BeFalse())
					})
				})

				When("a filter is specified", func() {
					BeforeEach(func() {
						s.Filter = "kind=user,metadata.namespace=default"
					})

					It("is included in the request", func() {
						Expect(backstageRequest.URL.Query().Get("filter")).To(Equal("kind=user,metadata.namespace=default"))
					})
				})
			})

			Context("auth", func() {
				When("an unsigned token is given", func() {
					BeforeEach(func() {
						s.Token = "static-token"
						s.SignJWT = lo.ToPtr(false)
					})

					It("sends it as a bearer token", func() {
						Expect(backstageRequest.Header.Get("Authorization")).To(Equal("Bearer static-token"))
					})

					When("a custom header is given", func() {
						BeforeEach(func() {
							s.Header = "X-Backstage-Auth"
						})

						It("sends the bearer token in that header instead", func() {
							Expect(backstageRequest.Header.Get("X-Backstage-Auth")).To(Equal("Bearer static-token"))
							Expect(backstageRequest.Header.Get("Authorization")).To(BeEmpty())
						})
					})
				})

				When("extra headers are given", func() {
					BeforeEach(func() {
						os.Setenv("TEST_BACKSTAGE_PROXY_SECRET_2", "from-env")
						DeferCleanup(os.Unsetenv, "TEST_BACKSTAGE_PROXY_SECRET_2")

						var parsed source.SourceBackstage
						Expect(json.Unmarshal([]byte(`{
							"endpoint": "https://example.com/api/catalog/entities/by-query",
							"headers": {
								"X-Proxy-Client-Id": "client-id",
								"X-Proxy-Secret": "$(TEST_BACKSTAGE_PROXY_SECRET_2)"
							}
						}`), &parsed)).To(Succeed())
						s = parsed
					})

					It("sends them as-is, substituting environment variables", func() {
						Expect(backstageRequest.Header.Get("X-Proxy-Client-Id")).To(Equal("client-id"))
						Expect(backstageRequest.Header.Get("X-Proxy-Secret")).To(Equal("from-env"))
						Expect(backstageRequest.Header.Get("Authorization")).To(BeEmpty())
					})
				})
			})
		})

		Describe("Load with pagination", func() {
			BeforeEach(func() {
				s = source.SourceBackstage{
					Endpoint: "https://example.com/api/catalog/entities/by-query",
					PageSize: 1,
				}

				client = cleanhttp.DefaultClient()
				mock = httpmock.NewMockTransport()
				client.Transport = mock
			})

			When("the page size is 1 and the response is paginated", func() {
				BeforeEach(func() {
					mock.RegisterResponderWithQuery(
						http.MethodGet,
						"https://example.com/api/catalog/entities/by-query",
						"limit=1",
						func(req *http.Request) (*http.Response, error) {
							resp, err := httpmock.NewJsonResponse(http.StatusOK, map[string]any{
								"items": []any{
									json.RawMessage(`{"kind":"Component","metadata":{"name":"test_a"}}`),
								},
								"total": 2,
								"pageInfo": map[string]any{
									"nextCursor": "b",
									"prevCursor": "a",
								},
							})
							Expect(err).To(Succeed())
							return resp, nil
						})
					mock.RegisterResponderWithQuery(
						http.MethodGet,
						"https://example.com/api/catalog/entities/by-query",
						"limit=1&cursor=b",
						func(req *http.Request) (*http.Response, error) {
							resp, err := httpmock.NewJsonResponse(http.StatusOK, map[string]any{
								"items": []any{
									json.RawMessage(`{"kind":"Component","metadata":{"name":"test_b"}}`),
								},
								"total": 2,
								"pageInfo": map[string]any{
									"nextCursor": "",
									"prevCursor": "b",
								},
							})
							Expect(err).To(Succeed())
							return resp, nil
						})
				})

				var sourceEntries []*source.SourceEntry

				JustBeforeEach(func() {
					var err error
					sourceEntries, err = s.Load(ctx, logger, client)
					Expect(err).NotTo(HaveOccurred())
				})

				It("returns the entries", func() {
					Expect(sourceEntries).To(HaveLen(2))
					Expect(sourceEntries[0].Origin).To(Equal("backstage (endpoint=https://example.com/api/catalog/entities/by-query)"))
					Expect(sourceEntries[0].Content).To(MatchJSON(`{"kind":"Component","metadata":{"name":"test_a"}}`))
					Expect(sourceEntries[1].Origin).To(Equal("backstage (endpoint=https://example.com/api/catalog/entities/by-query)"))
					Expect(sourceEntries[1].Content).To(MatchJSON(`{"kind":"Component","metadata":{"name":"test_b"}}`))
				})
			})

		})
		Describe("Load with a filter that names several kinds", func() {
			var kindFilters chan string

			BeforeEach(func() {
				s.Filter = "kind=component,metadata.namespace=default,kind=User,kind=user"
				s.PageSize = 1
				s.ParallelKinds = true

				// Each kind has two pages: the cursor is the kind's filter plus a page number.
				kindFilters = make(chan string, 10)
				mock.RegisterResponder(
					http.MethodGet,
					"https://example.com/api/catalog/entities/by-query",
					func(req *http.Request) (*http.Response, error) {
						filter := req.URL.Query().Get("filter")
						kindFilters <- filter

						name, nextCursor := filter+" page 1", "2"
						if req.URL.Query().Get("cursor") == "2" {
							name, nextCursor = filter+" page 2", ""
						}

						return httpmock.NewJsonResponse(http.StatusOK, map[string]any{
							"items":    []any{map[string]any{"metadata": map[string]any{"name": name}}},
							"pageInfo": map[string]any{"nextCursor": nextCursor},
						})
					},
				)
			})

			It("loads each kind as its own query, in the order of the filter", func() {
				sourceEntries, err := s.Load(ctx, logger, client)
				Expect(err).NotTo(HaveOccurred())

				names := lo.Map(sourceEntries, func(entry *source.SourceEntry, _ int) string {
					var entity struct {
						Metadata struct {
							Name string `json:"name"`
						} `json:"metadata"`
					}
					Expect(json.Unmarshal(entry.Content, &entity)).To(Succeed())
					return entity.Metadata.Name
				})
				Expect(names).To(Equal([]string{
					"kind=component,metadata.namespace=default page 1",
					"kind=component,metadata.namespace=default page 2",
					"kind=User,metadata.namespace=default page 1",
					"kind=User,metadata.namespace=default page 2",
				}))

				close(kindFilters)
				Expect(lo.ChannelToSlice(kindFilters)).To(HaveLen(4))
			})

			It("loads the filter as one query when parallel kinds is off", func() {
				s.ParallelKinds = false

				sourceEntries, err := s.Load(ctx, logger, client)
				Expect(err).NotTo(HaveOccurred())
				Expect(sourceEntries).To(HaveLen(2))

				close(kindFilters)
				Expect(lo.Uniq(lo.ChannelToSlice(kindFilters))).To(Equal([]string{s.Filter}))
			})

			It("fails when one kind fails", func() {
				mock.RegisterResponderWithQuery(
					http.MethodGet,
					"https://example.com/api/catalog/entities/by-query",
					"limit=1&filter=kind%3DUser%2Cmetadata.namespace%3Ddefault",
					httpmock.NewStringResponder(http.StatusInternalServerError, "broken"),
				)

				_, err := s.Load(ctx, logger, client)
				Expect(err).To(MatchError(ContainSubstring("received error from Backstage")))
			})
		})
	})

	Context("with stream", func() {
		var backstageRequests []*http.Request

		BeforeEach(func() {
			s = source.SourceBackstage{
				Endpoint: "https://example.com/api/catalog/entities/by-query",
				Stream:   true,
				PageSize: 50,
				Filter:   "kind=component,kind=user",
			}

			client = cleanhttp.DefaultClient()
			mock = httpmock.NewMockTransport()
			client.Transport = mock

			backstageRequests = nil
		})

		respondWith := func(status int, body string) {
			mock.RegisterResponder(
				http.MethodGet,
				"https://example.com/api/catalog/entities",
				func(req *http.Request) (*http.Response, error) {
					backstageRequests = append(backstageRequests, req)
					return httpmock.NewStringResponse(status, body), nil
				},
			)
		}

		It("loads every entity from one request to /entities, with no pagination", func() {
			respondWith(http.StatusOK, `[
				{"kind":"Component","metadata":{"name":"test_a"}},
				{"kind":"User","metadata":{"name":"test_b"}}
			]`)

			sourceEntries, err := s.Load(ctx, logger, client)
			Expect(err).NotTo(HaveOccurred())

			Expect(sourceEntries).To(HaveLen(2))
			Expect(sourceEntries[0].Origin).To(Equal("backstage (endpoint=https://example.com/api/catalog/entities/by-query)"))
			Expect(sourceEntries[0].Content).To(MatchJSON(`{"kind":"Component","metadata":{"name":"test_a"}}`))
			Expect(sourceEntries[1].Content).To(MatchJSON(`{"kind":"User","metadata":{"name":"test_b"}}`))

			// Backstage only streams when the request has neither limit nor offset.
			Expect(backstageRequests).To(HaveLen(1))
			Expect(backstageRequests[0].URL.Query()).To(Equal(url.Values{
				"filter": []string{"kind=component,kind=user"},
			}))
		})

		It("lets Backstage compress the response by default", func() {
			respondWith(http.StatusOK, `[]`)

			_, err := s.Load(ctx, logger, client)
			Expect(err).NotTo(HaveOccurred())
			// With no header on the request, Go's HTTP transport asks for gzip.
			Expect(backstageRequests[0].Header.Get("Accept-Encoding")).To(BeEmpty())
		})

		It("asks for an uncompressed response when compression is off", func() {
			s.Compression = lo.ToPtr(false)
			respondWith(http.StatusOK, `[]`)

			_, err := s.Load(ctx, logger, client)
			Expect(err).NotTo(HaveOccurred())
			Expect(backstageRequests[0].Header.Get("Accept-Encoding")).To(Equal("identity"))
		})

		It("accepts the /entities endpoint, and sends no filter when there is none", func() {
			s.Endpoint = "https://example.com/api/catalog/entities"
			s.Filter = ""
			respondWith(http.StatusOK, `[]`)

			sourceEntries, err := s.Load(ctx, logger, client)
			Expect(err).NotTo(HaveOccurred())
			Expect(sourceEntries).To(BeEmpty())
			Expect(backstageRequests[0].URL.RawQuery).To(BeEmpty())
		})

		It("fails when the response ends before the array does", func() {
			respondWith(http.StatusOK, `[{"kind":"Component","metadata":{"name":"test_a"}},{"kind":"User"`)

			_, err := s.Load(ctx, logger, client)
			Expect(err).To(MatchError(ContainSubstring("parsing Backstage entries after 1 entities")))
		})

		It("fails when the response ends between two entities", func() {
			respondWith(http.StatusOK, `[{"kind":"Component","metadata":{"name":"test_a"}}`)

			_, err := s.Load(ctx, logger, client)
			Expect(err).To(MatchError(ContainSubstring("parsing Backstage entries after 1 entities")))
		})

		It("fails when the response is not an array", func() {
			respondWith(http.StatusOK, `{"items":[]}`)

			_, err := s.Load(ctx, logger, client)
			Expect(err).To(MatchError(ContainSubstring("expected a JSON array of entities")))
		})

		It("fails when Backstage returns an error", func() {
			respondWith(http.StatusNotFound, `not found`)

			_, err := s.Load(ctx, logger, client)
			Expect(err).To(MatchError(ContainSubstring("received error from Backstage: 404")))
		})

		It("rejects an endpoint that is not a catalog entities endpoint", func() {
			s.Endpoint = "https://example.com/api/catalog/locations"

			_, err := s.Load(ctx, logger, client)
			Expect(err).To(MatchError(ContainSubstring("Backstage endpoint must have path of")))
		})
	})

	// Paginating a large catalog used to open one TCP connection per page, which could
	// exhaust the NAT source port pool. This drives the real Source.Load path (and so the
	// shared pooled client) against a real server, and counts the connections it accepts.
	Describe("connection reuse", func() {
		var (
			server   *httptest.Server
			newConns atomic.Int32
		)

		BeforeEach(func() {
			newConns.Store(0)

			// Three pages of one entry each, chained by cursor.
			nextCursor := map[string]string{"": "cursor-2", "cursor-2": "cursor-3", "cursor-3": ""}
			name := map[string]string{"": "test_a", "cursor-2": "test_b", "cursor-3": "test_c"}

			server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// This handler runs on an httptest server goroutine, not the spec
				// goroutine, so a failing assertion below would otherwise crash the
				// suite rather than be reported against this spec.
				defer GinkgoRecover()

				cursor := r.URL.Query().Get("cursor")

				w.Header().Set("Content-Type", "application/json")
				Expect(json.NewEncoder(w).Encode(map[string]any{
					"items": []any{
						json.RawMessage(fmt.Sprintf(`{"kind":"Component","metadata":{"name":%q}}`, name[cursor])),
					},
					"pageInfo": map[string]any{"nextCursor": nextCursor[cursor]},
				})).To(Succeed())
			}))
			server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
				if state == http.StateNew {
					newConns.Add(1)
				}
			}
			server.Start()
			DeferCleanup(server.Close)
		})

		It("reuses a single connection across paginated requests", func() {
			src := source.Source{
				Backstage: &source.SourceBackstage{
					Endpoint: source.Credential(server.URL + "/api/catalog/entities/by-query"),
					PageSize: 1,
				},
			}

			sourceEntries, err := src.Load(ctx, logger)
			Expect(err).NotTo(HaveOccurred())
			Expect(sourceEntries).To(HaveLen(3), "should have paginated through all three pages")

			Expect(newConns.Load()).To(BeEquivalentTo(1),
				"three requests should share one TCP connection, not open one each")
		})
	})
})
