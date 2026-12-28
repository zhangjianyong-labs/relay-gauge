package relaygauge

import (
	"context"
	"database/sql"
	"errors"
)

const priceProxyDDL = `CREATE TABLE IF NOT EXISTS official_price_proxy_bindings (
 node_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
 proxy_node_id CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 CONSTRAINT price_proxy_node_fk FOREIGN KEY (proxy_node_id) REFERENCES proxy_nodes(id)
) ENGINE=InnoDB`

type priceProxyView struct {
	Node      string `json:"node"`
	NodeID    string `json:"node_id_short"`
	ID        string `json:"proxy_node_id"`
	Name      string `json:"name"`
	Available bool   `json:"available"`
}

func (s *store) priceProxy(ctx context.Context, tx *sql.Tx) (priceProxyView, error) {
	v := priceProxyView{Node: s.node, NodeID: shortNodeID(s.nodeID)}
	err := tx.QueryRowContext(ctx, `SELECT b.proxy_node_id,n.name,n.available FROM official_price_proxy_bindings b
 JOIN proxy_nodes n ON n.id=b.proxy_node_id AND n.node_id=b.node_id WHERE b.node_id=?`, s.nodeID).Scan(&v.ID, &v.Name, &v.Available)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return v, err
}

func (s *store) savePriceProxy(binding string) error {
	c, err := s.currentConfig()
	if err != nil {
		return err
	}
	if binding != "" && c.nodes[binding] == nil {
		return validationError("代理节点不可用，请重新选择。")
	}
	if binding == c.priceProxy.ID {
		return nil
	}
	return s.commitConfig(s.ctx, func(ctx context.Context, tx *sql.Tx, next *nodeConfig) error {
		saved, err := s.priceProxy(ctx, tx)
		if err != nil {
			return err
		}
		if saved != c.priceProxy || next.priceProxy != c.priceProxy {
			return errConfigConflict
		}
		next.priceProxy = priceProxyView{Node: s.node, NodeID: shortNodeID(s.nodeID)}
		if binding == "" {
			_, err := tx.ExecContext(ctx, "DELETE FROM official_price_proxy_bindings WHERE node_id=?", s.nodeID)
			return err
		}
		if next.nodes[binding] != c.nodes[binding] {
			return errConfigConflict
		}
		err = tx.QueryRowContext(ctx, "SELECT name FROM proxy_nodes WHERE node_id=? AND id=? AND available=1 FOR UPDATE", s.nodeID, binding).Scan(&next.priceProxy.Name)
		if errors.Is(err, sql.ErrNoRows) {
			return validationError("代理节点不可用，请重新选择。")
		}
		if err != nil {
			return err
		}
		next.priceProxy.ID, next.priceProxy.Available = binding, true
		_, err = tx.ExecContext(ctx, `INSERT INTO official_price_proxy_bindings(node_id,proxy_node_id) VALUES(?,?)
 ON DUPLICATE KEY UPDATE proxy_node_id=VALUES(proxy_node_id)`, s.nodeID, binding)
		return err
	})
}

func (s *store) wakePrices() { signalBackground(s.priceWake) }
