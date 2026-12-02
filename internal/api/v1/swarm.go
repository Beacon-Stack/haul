package v1

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"github.com/beacon-stack/haul/internal/core/swarm"
	"github.com/beacon-stack/haul/internal/core/torrent"
)

type swarmInput struct {
	Hash  string `path:"hash" doc:"Torrent info hash"`
	Fresh bool   `query:"fresh" doc:"Ask the trackers again instead of reusing an answer under five minutes old"`
}

type swarmOutput struct {
	Body *torrent.SwarmInfo
}

// maxSwarmCheckItems bounds one check request. Pilot and Prism send the
// top of a result list, not all of it.
const maxSwarmCheckItems = 50

type swarmCheckInput struct {
	Body struct {
		Items []swarm.Target `json:"items" maxItems:"50" doc:"Torrents to check: info hash and the trackers from its magnet link"`
	}
}

type swarmCheckOutput struct {
	Body struct {
		Results []swarm.Report `json:"results"`
	}
}

// RegisterSwarmRoutes registers the swarm diagnosis endpoints.
func RegisterSwarmRoutes(api huma.API, session *torrent.Session) {
	huma.Register(api, huma.Operation{
		OperationID: "get-torrent-swarm",
		Method:      http.MethodGet,
		Path:        "/api/v1/torrents/{hash}/swarm",
		Summary:     "Why a torrent has the peers it has",
		Description: "What trackers report, how many peers Haul has found, and how many it is connected to.",
		Tags:        []string{"Torrents"},
	}, func(ctx context.Context, input *swarmInput) (*swarmOutput, error) {
		info, err := session.Swarm(ctx, input.Hash, input.Fresh)
		if err != nil {
			return nil, huma.Error404NotFound(err.Error())
		}
		return &swarmOutput{Body: info}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "check-swarms",
		Method:      http.MethodPost,
		Path:        "/api/v1/swarm/check",
		Summary:     "Ask trackers how many seeders torrents have",
		Description: "Scrapes trackers for torrents that need not be in Haul. Nothing is added or announced. " +
			"Per-tracker detail is left out; use the torrent's swarm endpoint for that.",
		Tags: []string{"Torrents"},
	}, func(ctx context.Context, input *swarmCheckInput) (*swarmCheckOutput, error) {
		items := input.Body.Items
		if len(items) > maxSwarmCheckItems {
			items = items[:maxSwarmCheckItems]
		}
		out := &swarmCheckOutput{}
		out.Body.Results = []swarm.Report{}
		for _, r := range session.CheckSwarms(ctx, items) {
			r.Trackers = nil
			out.Body.Results = append(out.Body.Results, r)
		}
		return out, nil
	})
}
