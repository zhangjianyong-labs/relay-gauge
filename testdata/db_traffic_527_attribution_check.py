"""Standard-library checks for the #527 attribution sidecar verifier."""
import copy
import hashlib
import json
from pathlib import Path
import sys
import unittest

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from scripts.db_traffic_527_attribution import verify_attribution


SQL_TEXT = "SELECT @@server_uuid, DATABASE(), CURRENT_USER()"
SOURCE = f'''package relaygauge\nfunc (t databaseTarget) checkConnection() error {{\n QueryRowContext(ctx, "{SQL_TEXT}")\n return nil\n}}\n'''


def checksum(value):
    return hashlib.sha256(json.dumps(value, sort_keys=True, allow_nan=False).encode()).hexdigest()


def report(index, scenario="quiet", arm="A", node_rows=None):
    nodes = [{"Rows": copy.deepcopy(node_rows or [])}, {"Rows": []}]
    obj = {"contract": "527-v1", "formal": True, "status": "pass", "run_id": f"{index:032x}",
           "scenario": scenario, "arm": arm, "base": "a" * 40 if arm == "A" else "b" * 40,
           "window": {"Nodes": nodes}}
    obj["checksum"] = checksum(obj)
    return obj


def diagnostic(scenario, index, sql=2, sent=106, received=484):
    obj = {"contract": "diagnostic-only", "formal": False, "status": "pass",
           "run_id": f"{100 + index:032x}", "scenario": scenario,
           "window": {"Nodes": [{"Rows": [{"Stage": "unattributed", "Detail": "databaseIdentity",
                    "Pool": "main", "Business": "unattributed", "Kind": "read", "SQL": sql,
                    "Sent": sent, "Received": received}]}, {"Rows": [{"Stage": "unattributed",
                    "Detail": "databaseIdentity", "Pool": "main", "Business": "unattributed",
                    "Kind": "read", "SQL": sql, "Sent": sent, "Received": received}]}]}}
    obj["checksum"] = checksum(obj)
    return obj


def fixture():
    formal = [report(i, "idle" if i == 1 else "fault", "A" if i < 9 else "B") for i in range(18)]
    formal[0]["scenario"] = "idle"
    row = {"Pool": "main", "Business": "unattributed", "Kind": "read", "Stage": "unattributed",
           "Detail": "", "SQL": 66, "Sent": 3498, "Received": 15972}
    formal[0]["window"]["Nodes"][0]["Rows"] = [row]
    formal[0]["window"]["Nodes"][1]["Rows"] = [row]
    formal[0]["checksum"] = checksum({k: v for k, v in formal[0].items() if k != "checksum"})
    diags = [diagnostic("quiet", 1), diagnostic("relay", 2, 11, 583, 2662)]
    sidecar = {"schema": "527-identity-attribution-v1", "sql": SQL_TEXT,
               "source": {"commit": "a" * 40, "path": "internal/relaygauge/db_identity.go",
                          "sha256": hashlib.sha256(SOURCE.encode()).hexdigest()},
               "diagnostics": [{"scenario": d["scenario"], "run_id": d["run_id"], "checksum": d["checksum"]}
                               for d in diags],
               "mappings": []}
    for node, raw in enumerate((formal[0]["window"]["Nodes"][0]["Rows"][0], formal[0]["window"]["Nodes"][1]["Rows"][0])):
        sidecar["mappings"].append({"run_id": formal[0]["run_id"], "checksum": formal[0]["checksum"],
            "scenario": "idle", "arm": "A", "node_index": node, "row": raw,
            "diagnostic_run_id": diags[1]["run_id"], "diagnostic_checksum": diags[1]["checksum"],
            "diagnostic_multiplier": 6, "equivalent_idle_claim": False})
    return formal, diags, sidecar


class AttributionTests(unittest.TestCase):
    def check(self, formal, diags, sidecar):
        return verify_attribution(formal, diags, sidecar, SOURCE)

    def test_accepts_exact_attribution_but_never_claims_idle_equivalence(self):
        result = self.check(*fixture())
        self.assertEqual(result["mapped_rows"], 2)
        self.assertFalse(result["raw_verdict_overridden"])
        self.assertFalse(result["idle_equivalent_target_pass"])

    def test_tampered_mapping_is_rejected(self):
        f, d, s = fixture(); s["mappings"][0]["row"]["Sent"] += 1
        with self.assertRaises(ValueError): self.check(f, d, s)

    def test_wrong_formal_checksum_is_rejected(self):
        f, d, s = fixture(); s["mappings"][0]["checksum"] = "0" * 64
        with self.assertRaises(ValueError): self.check(f, d, s)

    def test_omitted_and_duplicate_mappings_are_rejected(self):
        f, d, s = fixture(); s["mappings"].pop()
        with self.assertRaises(ValueError): self.check(f, d, s)
        f, d, s = fixture(); s["mappings"].append(copy.deepcopy(s["mappings"][0]))
        with self.assertRaises(ValueError): self.check(f, d, s)

    def test_wrong_diagnostic_checksum_is_rejected(self):
        f, d, s = fixture(); s["mappings"][0]["diagnostic_checksum"] = "0" * 64
        with self.assertRaises(ValueError): self.check(f, d, s)


if __name__ == "__main__":
    unittest.main()
