package graphql

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/jensneuse/abstractlogger"
	"github.com/stretchr/testify/require"

	"github.com/TykTechnologies/graphql-go-tools/pkg/engine/datasource/graphql_datasource"
)

func TestExecutionEngineV2_NullableFederatedEntityBatch(t *testing.T) {
	const mergedSDL = `
		type Query { items: [Item!]! }
		type Item { id: ID! product: Product }
		type Product { id: ID! name: String! }
	`
	const catalogSDL = `
		extend type Query { items: [Item!]! }
		type Item { id: ID! product: Product }
		extend type Product @key(fields: "id") { id: ID! @external }
	`
	const productsSDL = `type Product @key(fields: "id") { id: ID! name: String! }`
	for _, tc := range []struct {
		name    string
		items   string
		want    string
		batches [][]string
	}{
		{
			name:    "leading null",
			items:   `[{"id":"a","product":null},{"id":"b","product":{"id":"1","__typename":"Product"}}]`,
			want:    `{"data":{"items":[{"id":"a","product":null},{"id":"b","product":{"name":"Desk lamp"}}]}}`,
			batches: [][]string{{"1"}},
		},
		{
			name:    "trailing null",
			items:   `[{"id":"b","product":{"id":"1","__typename":"Product"}},{"id":"a","product":null}]`,
			want:    `{"data":{"items":[{"id":"b","product":{"name":"Desk lamp"}},{"id":"a","product":null}]}}`,
			batches: [][]string{{"1"}},
		},
		{
			name:    "null after deduplicated entities",
			items:   `[{"id":"a","product":{"id":"1","__typename":"Product"}},{"id":"b","product":{"id":"1","__typename":"Product"}},{"id":"c","product":null},{"id":"d","product":{"id":"2","__typename":"Product"}}]`,
			want:    `{"data":{"items":[{"id":"a","product":{"name":"Desk lamp"}},{"id":"b","product":{"name":"Desk lamp"}},{"id":"c","product":null},{"id":"d","product":{"name":"Notebook"}}]}}`,
			batches: [][]string{{"1", "2"}},
		},
		{
			name:  "all null",
			items: `[{"id":"a","product":null},{"id":"b","product":null}]`,
			want:  `{"data":{"items":[{"id":"a","product":null},{"id":"b","product":null}]}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			catalog := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"data":{"items":%s}}`, tc.items)
			}))
			defer catalog.Close()

			var batches [][]string
			var mu sync.Mutex
			products := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					Variables struct {
						Representations []struct{ ID string }
					}
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				ids := make([]string, 0, len(request.Variables.Representations))
				entities := make([]map[string]string, 0, len(request.Variables.Representations))
				names := map[string]string{"1": "Desk lamp", "2": "Notebook"}
				for _, representation := range request.Variables.Representations {
					ids = append(ids, representation.ID)
					var entity map[string]string
					if name, found := names[representation.ID]; found {
						entity = map[string]string{"__typename": "Product", "name": name}
					}
					entities = append(entities, entity)
				}
				mu.Lock()
				batches = append(batches, ids)
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"_entities": entities}})
			}))
			defer products.Close()

			factory := NewFederationEngineConfigFactory([]graphql_datasource.Configuration{
				{
					Fetch:      graphql_datasource.FetchConfiguration{URL: catalog.URL, Method: http.MethodPost},
					Federation: graphql_datasource.FederationConfiguration{Enabled: true, ServiceSDL: catalogSDL},
				},
				{
					Fetch:      graphql_datasource.FetchConfiguration{URL: products.URL, Method: http.MethodPost},
					Federation: graphql_datasource.FederationConfiguration{Enabled: true, ServiceSDL: productsSDL},
				},
			}, graphql_datasource.NewBatchFactory())
			require.NoError(t, factory.SetMergedSchemaFromString(mergedSDL))
			config, err := factory.EngineV2Configuration()
			require.NoError(t, err)
			config.EnableDataLoader(true)
			config.EnableSingleFlight(true)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			engine, err := NewExecutionEngineV2(ctx, abstractlogger.NoopLogger, config)
			require.NoError(t, err)
			writer := NewEngineResultWriter()
			operation := &Request{Query: `query { items { id product { name } } }`}
			require.NoError(t, engine.Execute(ctx, operation, &writer))
			require.JSONEq(t, tc.want, writer.String())
			mu.Lock()
			defer mu.Unlock()
			require.Equal(t, tc.batches, batches)
		})
	}
}
