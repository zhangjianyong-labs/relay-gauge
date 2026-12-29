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


def reseal(obj):
    obj["checksum"] = checksum({key: value for key, value in obj.items() if key != "checksum"})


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

    def test_b_arm_unattributed_row_is_outside_mapping_coverage(self):
        f, d, s = fixture()
        f[9]["window"]["Nodes"][0]["Rows"] = [{"Pool": "main", "Business": "unattributed",
            "Kind": "read", "Stage": "unattributed", "Detail": "", "SQL": 7,
            "Sent": 53, "Received": 241}]
        reseal(f[9])
        result = self.check(f, d, s)
        self.assertEqual(result["mapped_rows"], 2)
        self.assertFalse(result["raw_verdict_overridden"])

    def test_b_arm_row_cannot_be_added_to_sidecar(self):
        f, d, s = fixture()
        row = {"Pool": "main", "Business": "unattributed", "Kind": "read",
               "Stage": "unattributed", "Detail": "", "SQL": 7, "Sent": 53, "Received": 241}
        f[9]["window"]["Nodes"][0]["Rows"] = [row]
        reseal(f[9])
        mapping = copy.deepcopy(s["mappings"][0])
        mapping.update(run_id=f[9]["run_id"], checksum=f[9]["checksum"], arm="B", row=row, node_index=0)
        s["mappings"].append(mapping)
        with self.assertRaises(ValueError): self.check(f, d, s)

    def test_diagnostic_signature_must_match_same_node(self):
        f, d, s = fixture()
        # Node 1 retains the matching signature; node 0 is deliberately different.
        d[1]["window"]["Nodes"][0]["Rows"][0]["SQL"] = 12
        reseal(d[1])
        s["diagnostics"][1]["checksum"] = d[1]["checksum"]
        for mapping in s["mappings"]:
            if mapping["diagnostic_run_id"] == d[1]["run_id"]:
                mapping["diagnostic_checksum"] = d[1]["checksum"]
        with self.assertRaises(ValueError): self.check(f, d, s)


if __name__ == "__main__":
    unittest.main()
