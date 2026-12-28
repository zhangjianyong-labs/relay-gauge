package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"

	"relaygauge/internal/responses"
)

// Historical targets are immutable, including when a terminal request is
// replayed. No join against live station, endpoint or proxy configuration.
const requestEndpointDDL = `CREATE TABLE IF NOT EXISTS codex_request_endpoints (
 request_id VARCHAR(80) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
 endpoint_id BIGINT NOT NULL, name TEXT NOT NULL, base_url TEXT NOT NULL,
 endpoint_version BIGINT NOT NULL, route_version BIGINT NOT NULL, selection_version BIGINT NOT NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`

type endpointHistory struct {
	SelectionVersion int64  `json:"selection_version,omitempty"`
	InstanceID       string `json:"instance_id,omitempty"`
	EndpointID       int64  `json:"endpoint_id,omitempty"`
	EndpointName     string `json:"endpoint_name,omitempty"`
	EndpointURL      string `json:"endpoint_url,omitempty"`
	EndpointVersion  int64  `json:"endpoint_version,omitempty"`
	RouteVersion     int64  `json:"route_version,omitempty"`
}

const requestEndpointFields = `COALESCE(r.node_id,rn.node_id,''),COALESCE(IF(r.node_id IS NULL,ep.endpoint_id,r.endpoint_id),0),COALESCE(IF(r.node_id IS NULL,ep.name,r.endpoint_name),''),COALESCE(IF(r.node_id IS NULL,ep.base_url,r.endpoint_url),''),COALESCE(IF(r.node_id IS NULL,ep.endpoint_version,r.endpoint_version),0),COALESCE(IF(r.node_id IS NULL,ep.route_version,r.route_version),0),COALESCE(IF(r.node_id IS NULL,ep.selection_version,r.selection_version),0)`
const requestEndpointJoins = ` LEFT JOIN codex_relay_request_nodes rn ON rn.request_id=r.id LEFT JOIN codex_request_endpoints ep ON ep.request_id=r.id `

// Both the paged and detailed request views end with requestEndpointFields.
func (h *endpointHistory) scanRequest(rows *sql.Rows, fields ...any) error {
	return rows.Scan(append(fields, &h.InstanceID, &h.EndpointID, &h.EndpointName, &h.EndpointURL, &h.EndpointVersion, &h.RouteVersion, &h.SelectionVersion)...)
}

func (r egressSnapshot) requestEndpoint() responses.EndpointSnapshot {
	return responses.EndpointSnapshot{EndpointID: r.endpointID, EndpointVersion: r.endpointVersion, EndpointName: r.endpointName, RouteVersion: r.version, SelectionVersion: r.selectionVersion}
}

const runEndpointDDL = `CREATE TABLE IF NOT EXISTS run_endpoints (
 run_id BIGINT PRIMARY KEY, proxy_node_id VARCHAR(64) NOT NULL, snapshot TEXT NOT NULL,
 FOREIGN KEY(run_id) REFERENCES runs(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`

func saveRunEndpoint(ctx context.Context, tx *sql.Tx, id int64, proxy string, h endpointHistory) error {
	data, err := json.Marshal(h)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO run_endpoints(run_id,proxy_node_id,snapshot) VALUES(?,?,?)`, id, proxy, data)
	return err
}
