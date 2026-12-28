package engine

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Slither is Crytic / Trail of Bits' static analyzer for Solidity. Invoked as
// `slither . --json -`, it emits a single JSON report to stdout shaped like:
//
//	{
//	  "success": true,
//	  "error": null,
//	  "results": {
//	    "detectors": [
//	      {
//	        "check": "reentrancy-eth",
//	        "impact": "High",
//	        "confidence": "Medium",
//	        "description": "...",
//	        "elements": [
//	          {
//	            "type": "function",
//	            "name": "withdrawAll",
//	            "source_mapping": {
//	              "filename_relative": "contracts/reentrancy.sol",
//	              "filename_short": "reentrancy.sol",
//	              "lines": [29, 30, 31, 32, 33, 34, 35]
//	            }
//	          }
//	        ]
//	      }
//	    ]
//	  }
//	}
//
// Kept in its own file (mirroring aderyn.go) so each static-analyzer adapter
// is self-contained and referenced by ID from tools.go's builtinAdapters map.

type slitherReport struct {
	Success bool           `json:"success"`
	Error   any            `json:"error"`
	Results slitherResults `json:"results"`
}

type slitherResults struct {
	Detectors []slitherDetector `json:"detectors"`
}

type slitherDetector struct {
	Check       string           `json:"check"`
	Impact      string           `json:"impact"`
	Confidence  string           `json:"confidence"`
	Description string           `json:"description"`
	Elements    []slitherElement `json:"elements"`
}

type slitherElement struct {
	Type          string               `json:"type"`
	Name          string               `json:"name"`
	SourceMapping slitherSourceMapping `json:"source_mapping"`
}

type slitherSourceMapping struct {
	FilenameRelative string `json:"filename_relative"`
	FilenameShort    string `json:"filename_short"`
	Lines            []int  `json:"lines"`
}

// parseSlither decodes Slither's `--json -` output into normalized Findings.
// Falls back to nil findings when no JSON object is present on stdout.
func parseSlither(toolID, stdout, _ string) ([]Finding, error) {
	payload := extractJSONObject(stdout)
	if payload == "" {
		return nil, nil
	}
	var root slitherReport
	if err := json.Unmarshal([]byte(payload), &root); err != nil {
		return nil, fmt.Errorf("slither json: %w", err)
	}
	out := make([]Finding, 0, len(root.Results.Detectors))
	for i, d := range root.Results.Detectors {
		check := firstNonEmptyN(d.Check, toolID, "slither")
		title := check
		if strings.TrimSpace(d.Confidence) != "" {
			title = fmt.Sprintf("%s (%s)", check, d.Confidence)
		}
		base := Finding{
			Severity: NormalizeSeverity(d.Impact),
			Title:    title,
			Body:     strings.TrimSpace(d.Description),
		}
		if len(d.Elements) == 0 {
			base.ID = fmt.Sprintf("%s-%d", check, i)
			out = append(out, base)
			continue
		}
		for j, el := range d.Elements {
			f := base
			f.ID = fmt.Sprintf("%s-%d-%d", check, i, j)
			f.File = firstNonEmptyN(el.SourceMapping.FilenameRelative, el.SourceMapping.FilenameShort)
			if len(el.SourceMapping.Lines) > 0 {
				f.Line = el.SourceMapping.Lines[0]
			}
			out = append(out, f)
		}
	}
	return out, nil
}
