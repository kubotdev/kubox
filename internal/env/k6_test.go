package env

import (
	"encoding/json"
	"testing"
)

// Both threshold encodings k6 can produce: bare bool (summary-export: true = crossed) and ok object (handleSummary: true = passed).
func TestDecodeThreshSemantics(t *testing.T) {
	cases := []struct {
		raw    string
		passed bool
		ok     bool
	}{
		{`true`, false, true}, // summary-export: crossed
		{`false`, true, true}, // summary-export: held
		{`{"ok":true}`, true, true},
		{`{"ok":false}`, false, true},
		{`{"fails":3}`, false, false}, // unknown shape: skipped
	}
	for _, c := range cases {
		passed, ok := decodeThresh(json.RawMessage(c.raw))
		if passed != c.passed || ok != c.ok {
			t.Errorf("decodeThresh(%s) = (%v, %v), want (%v, %v)", c.raw, passed, ok, c.passed, c.ok)
		}
	}
}

// Verbatim output of grafana/k6:0.54.0 `--summary-export` (checks threshold crossed, exit 1).
const realSummaryExport = `time="2026-11-30T22:57:55Z" level=error msg="thresholds on metrics 'checks' have been crossed"
   ✗ checks...............: 0.00%  0 out of 102585
===KUBOX_JSON===
{
    "root_group": {
        "name": "",
        "path": "",
        "id": "d41d8cd98f00b204e9800998ecf8427e",
        "groups": {},
        "checks": {
            "always-fails": {
                "name": "always-fails",
                "path": "::always-fails",
                "id": "309ab0d2e578cff177a2ae768fc5d616",
                "passes": 0,
                "fails": 102585
            }
        }
    },
    "metrics": {
        "iterations": {"count": 102585, "rate": 102560.83195019428},
        "checks": {
            "passes": 0,
            "fails": 102585,
            "thresholds": {"rate>0.99": true},
            "value": 0
        },
        "iteration_duration": {
            "avg": 0.00754178924794083,
            "min": 0.004602,
            "med": 0.005325,
            "max": 1.370932,
            "p(90)": 0.009028,
            "p(95)": 0.012806,
            "thresholds": {"p(99)<60000": false}
        }
    }
}
===KUBOX_JSON_END===
`

func TestParseK6ResultRealExport(t *testing.T) {
	res, err := parseK6Result(&ExecResult{Stdout: realSummaryExport, ExitCode: 1})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != "fail" || res.ExitCode != 1 {
		t.Fatalf("status = %q exit = %d, want fail/1", res.Status, res.ExitCode)
	}
	if c := res.Thresholds["checks_rate_gt_0.99"]; c.Pass {
		t.Errorf("crossed threshold = %+v, want Pass:false", c)
	}
	if c := res.Thresholds["iteration_duration_p99_lt_60000"]; !c.Pass {
		t.Errorf("held threshold = %+v, want Pass:true", c)
	}
	if len(res.Thresholds) != 2 {
		t.Errorf("threshold count = %d, want 2: %+v", len(res.Thresholds), res.Thresholds)
	}
}
