package ontology

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/wooring12/code-impact/internal/config"
)

type graphNode struct {
	ID           any    `json:"id"`
	Name         string `json:"name"`
	DatabaseName string `json:"database_name"`
	Description  string `json:"description"`
	ColumnsCount int    `json:"columns_count"`
}

// Client queries read-only table metadata from the ontology service.
type Client struct {
	baseURL    string
	httpClient *http.Client
	mu         sync.Mutex
	cachedAt   time.Time
	nodes      []graphNode
}

// NewClient constructs a read-only ontology client from configuration.
func NewClient(cfg config.Settings) *Client {
	return &Client{
		baseURL:    cfg.OntologyURL,
		httpClient: &http.Client{Timeout: 20 * time.Second},
	}
}

func (c *Client) getJSON(ctx context.Context, path string, dst any) error {
	if !strings.HasPrefix(path, "/api/exploration/graph") && !strings.HasPrefix(path, "/api/exploration/tables/") {
		return fmt.Errorf("disallowed ontology path: %s", path)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	body, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr != nil {
		return readErr
	}
	if resp.StatusCode >= 400 {
		return fmt.Errorf("ontology HTTP %d", resp.StatusCode)
	}
	return json.Unmarshal(body, dst)
}

func (c *Client) loadNodes(ctx context.Context) ([]graphNode, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if time.Since(c.cachedAt) <= 600*time.Second && c.nodes != nil {
		return c.nodes, nil
	}
	var payload struct {
		Data struct {
			Nodes []graphNode `json:"nodes"`
		} `json:"data"`
	}
	if err := c.getJSON(ctx, "/api/exploration/graph", &payload); err != nil {
		return nil, err
	}
	c.nodes = payload.Data.Nodes
	c.cachedAt = time.Now()
	return c.nodes, nil
}

// Table looks up one DB table's business meaning and associated glossary terms.
func (c *Client) Table(ctx context.Context, name, database string) (map[string]any, error) {
	lower := strings.ToLower(name)
	nodes, err := c.loadNodes(ctx)
	if err != nil {
		return nil, err
	}
	var found *graphNode
	for i := range nodes {
		if nodes[i].Name == lower && nodes[i].DatabaseName == database {
			found = &nodes[i]
			break
		}
	}
	if found == nil {
		return map[string]any{"table": lower, "database": database, "found": false}, nil
	}
	var details struct {
		Data struct {
			Terms []struct {
				Name              string   `json:"name"`
				Description       string   `json:"description"`
				RelationshipTypes []string `json:"relationship_types"`
			} `json:"terms"`
		} `json:"data"`
	}
	if err := c.getJSON(ctx, fmt.Sprintf("/api/exploration/tables/%v/details", found.ID), &details); err != nil {
		return nil, err
	}
	terms := make([]map[string]any, 0, len(details.Data.Terms))
	for _, t := range details.Data.Terms {
		terms = append(terms, map[string]any{
			"name":        t.Name,
			"description": t.Description,
			"relations":   t.RelationshipTypes,
		})
	}
	return map[string]any{
		"table":         lower,
		"database":      database,
		"found":         true,
		"description":   found.Description,
		"columns_count": found.ColumnsCount,
		"terms":         terms,
	}, nil
}

// TablesLike finds tables matching text in name or description.
func (c *Client) TablesLike(ctx context.Context, text, database string, limit int) ([]map[string]any, error) {
	if limit <= 0 {
		limit = 20
	}
	nodes, err := c.loadNodes(ctx)
	if err != nil {
		return nil, err
	}
	needle := strings.ToLower(text)
	out := make([]map[string]any, 0)
	for _, n := range nodes {
		if n.DatabaseName != database {
			continue
		}
		if strings.Contains(strings.ToLower(n.Name), needle) || strings.Contains(strings.ToLower(n.Description), needle) {
			out = append(out, map[string]any{
				"table":       n.Name,
				"description": n.Description,
			})
			if len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}
