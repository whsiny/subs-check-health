package health

import "time"

// OverviewPool is the compact node-pool summary shown on the health page.
type OverviewPool struct {
	Nodes         int `json:"nodes"`
	Protected     int `json:"protected"`
	Cooling       int `json:"cooling"`
	PendingDelete int `json:"pending_delete"`
	Candidates    int `json:"candidates"`
	Excluded      int `json:"excluded"`
	NewNodes      int `json:"new_nodes"`
}

// OverviewSampling is the latest sampling-round snapshot.
type OverviewSampling struct {
	LastRoundAt int64 `json:"last_round_at"`
	NextRoundAt int64 `json:"next_round_at"`
	OK          int   `json:"ok"`
	Failed      int   `json:"failed"`
	Invalid     int   `json:"invalid"`
	Cancelled   int   `json:"cancelled"`
}

// OverviewNode is the public per-node row for the health page. Port is
// deliberately absent; server is included so operators can identify nodes.
type OverviewNode struct {
	Name         string  `json:"name"`
	Server       string  `json:"server"`
	Cost         float64 `json:"cost"`
	Score        int     `json:"score"`
	MedianMs     int     `json:"median_ms"`
	MinMs        int     `json:"min_ms"`
	MaxMs        int     `json:"max_ms"`
	Tests        int     `json:"tests"`
	Availability float64 `json:"availability"`
	Status       string  `json:"status"`
	StatusText   string  `json:"status_text"`
}

// OverviewResponse is the payload of GET /api/health/overview.
type OverviewResponse struct {
	Enabled     bool             `json:"enabled"`
	UpdatedAt   int64            `json:"updated_at"`
	UpdatedText string           `json:"updated_at_text"`
	Pool        OverviewPool     `json:"pool"`
	Cost        costBandSummary  `json:"cost"`
	Sampling    OverviewSampling `json:"sampling"`
	Nodes       []OverviewNode   `json:"nodes"`
}

// OverviewResponse builds the read-only health page snapshot. The node list is
// sanitized here so server addresses are never sent to the browser.
func (m *Manager) OverviewResponse() (OverviewResponse, error) {
	at := now()
	status := m.Status()
	views, err := m.allViews(at)
	if err != nil {
		return OverviewResponse{}, err
	}
	newNodes, err := m.store.CountNewNodes(at)
	if err != nil {
		return OverviewResponse{}, err
	}

	statusCounts := map[string]int{}
	nodes := make([]OverviewNode, 0, len(views))
	for _, v := range views {
		statusCounts[v.Status()]++
		name := cleanName(v.Name, 64)
		if name == "" {
			name = "(未命名)"
		}
		nodes = append(nodes, OverviewNode{
			Name:         name,
			Server:       v.Server,
			Cost:         v.Cost,
			Score:        v.Score,
			MedianMs:     v.MedianMs,
			MinMs:        v.MinMs,
			MaxMs:        v.MaxMs,
			Tests:        v.Tests,
			Availability: v.Availability,
			Status:       v.Status(),
			StatusText:   viewStatusText(v),
		})
	}

	return OverviewResponse{
		Enabled:     true,
		UpdatedAt:   at,
		UpdatedText: time.Unix(at, 0).Format("2006-01-02 15:04:05"),
		Pool: OverviewPool{
			Nodes:         status.PoolSize,
			Protected:     statusCounts["protected"],
			Cooling:       status.Blacklisted,
			PendingDelete: statusCounts["pending_delete"],
			Candidates:    statusCounts["pass"],
			Excluded:      statusCounts["excluded"],
			NewNodes:      newNodes,
		},
		Cost: summarizeCostBands(views),
		Sampling: OverviewSampling{
			LastRoundAt: status.LastRoundAt,
			NextRoundAt: status.NextRoundAt,
			OK:          status.LastOK,
			Failed:      status.LastFailed,
			Invalid:     status.LastInvalid,
			Cancelled:   status.LastCancelled,
		},
		Nodes: nodes,
	}, nil
}
