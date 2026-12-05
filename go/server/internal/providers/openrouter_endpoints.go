package providers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
)

// fetchEndpoints reads OpenRouter's public endpoint list for one model
// (GET /api/v1/models/<model>/endpoints, no key needed) and groups it by
// host slug: the part of the endpoint's tag before the first "/"
// ("deepinfra/fp8/flex" → "deepinfra"), which is the name provider.order
// uses.
//
// status is 0 for a healthy endpoint and negative when OpenRouter takes it
// out of service; a host is up when any of its endpoints is.
func (p *Providers) fetchEndpoints(ctx context.Context, model string) (map[string]*endpointHost, error) {
	url, err := endpoint("OPENROUTER_API_BASE", "/api/v1/models/"+model+"/endpoints")
	if err != nil {
		return nil, err
	}
	resp, err := p.send(ctx, http.MethodGet, url, []header{{"Accept", "application/json"}}, nil)
	if err != nil {
		return nil, err
	}
	if !resp.ok() {
		return nil, fmt.Errorf("endpoint list: status %d", resp.status)
	}
	return parseEndpoints(resp.body)
}

// endpointList is the part of the answer the ranker reads.
type endpointList struct {
	Data struct {
		Endpoints []struct {
			ProviderName string   `json:"provider_name"`
			Tag          string   `json:"tag"`
			Status       *float64 `json:"status"`
			Pricing      struct {
				Prompt         string `json:"prompt"`
				Completion     string `json:"completion"`
				InputCacheRead string `json:"input_cache_read"`
			} `json:"pricing"`
		} `json:"endpoints"`
	} `json:"data"`
}

func parseEndpoints(body []byte) (map[string]*endpointHost, error) {
	var list endpointList
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, err
	}
	// An empty list would move every host down; treat it as a failed read.
	if len(list.Data.Endpoints) == 0 {
		return nil, errors.New("endpoint list is empty")
	}
	price := func(s string) (float64, bool) {
		f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
		if err != nil || f < 0 || math.IsInf(f, 0) || math.IsNaN(f) {
			return 0, false
		}
		return f, true
	}
	hosts := map[string]*endpointHost{}
	for _, e := range list.Data.Endpoints {
		slug, _, _ := strings.Cut(e.Tag, "/")
		slug = strings.TrimSpace(slug)
		if slug == "" {
			continue
		}
		h := hosts[slug]
		if h == nil {
			h = &endpointHost{Slug: slug, Name: e.ProviderName}
			hosts[slug] = h
		}
		up := e.Status != nil && *e.Status >= 0
		h.Up = h.Up || up
		// Only an endpoint that is up and has both a prompt and a completion
		// price can be priced; it keeps its prices together, so an estimate
		// never mixes two endpoints.
		in, okIn := price(e.Pricing.Prompt)
		out, okOut := price(e.Pricing.Completion)
		if !up || !okIn || !okOut {
			continue
		}
		cr, okCR := price(e.Pricing.InputCacheRead)
		h.Prices = append(h.Prices, priceTuple{Input: in, Output: out, CacheRead: cr, HasCacheRead: okCR})
	}
	return hosts, nil
}
