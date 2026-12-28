package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// slitherSampleJSON mirrors the shape of `slither --json -` output for the
// VulnerableToken.sol fixture under tests/fixtures/contracts/. Two detectors
// fire — a HIGH reentrancy + a LOW missing zero-address check — and a third
// detector emits no elements to exercise the no-elements branch.
const slitherSampleJSON = `{
  "success": true,
  "error": null,
  "results": {
    "detectors": [
      {
        "check": "reentrancy-eth",
        "impact": "High",
        "confidence": "High",
        "description": "Reentrancy in withdraw (VulnerableToken.sol#49-54)",
        "elements": [
          {
            "type": "function",
            "name": "withdraw",
            "source_mapping": {
              "filename_relative": "contracts/VulnerableToken.sol",
              "lines": [49, 50, 51, 52, 53, 54]
            }
          }
        ]
      },
      {
        "check": "missing-zero-check",
        "impact": "Low",
        "confidence": "Medium",
        "description": "transfer.to lacks a zero-address check",
        "elements": [
          {
            "type": "parameter",
            "name": "to",
            "source_mapping": {
              "filename_relative": "contracts/VulnerableToken.sol",
              "lines": [41]
            }
          },
          {
            "type": "parameter",
            "name": "newAdmin",
            "source_mapping": {
              "filename_relative": "contracts/VulnerableToken.sol",
              "lines": [57]
            }
          }
        ]
      },
      {
        "check": "solc-version",
        "impact": "Informational",
        "confidence": "High",
        "description": "Floating pragma is not recommended",
        "elements": []
      }
    ]
  }
}`

func TestParseSlither_DetectorsAndElements(t *testing.T) {
	got, err := parseSlither("slither", slitherSampleJSON, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// 1 (reentrancy element) + 2 (missing-zero-check elements) + 1 (solc-version, no elements) = 4
	if len(got) != 4 {
		t.Fatalf("expected 4 findings, got %d: %+v", len(got), got)
	}

	var highCount, lowCount, infoCount int
	var sawReentrancy, sawSecondZeroCheckInstance bool
	for _, f := range got {
		switch f.Severity {
		case SevHigh:
			highCount++
		case SevLow:
			lowCount++
		case SevInfo:
			infoCount++
		}
		if strings.HasPrefix(f.Title, "reentrancy-eth") {
			sawReentrancy = true
			if f.File != "contracts/VulnerableToken.sol" {
				t.Errorf("reentrancy finding file = %q, want contracts/VulnerableToken.sol", f.File)
			}
			if f.Line != 49 {
				t.Errorf("reentrancy finding line = %d, want 49 (first in source_mapping.lines)", f.Line)
			}
		}
		if strings.HasPrefix(f.Title, "missing-zero-check") && f.Line == 57 {
			sawSecondZeroCheckInstance = true
		}
	}
	if highCount != 1 {
		t.Errorf("expected 1 HIGH finding, got %d", highCount)
	}
	if lowCount != 2 {
		t.Errorf("expected 2 LOW findings (one per zero-check element), got %d", lowCount)
	}
	if infoCount != 1 {
		t.Errorf("expected 1 INFO finding for the elements-less detector, got %d", infoCount)
	}
	if !sawReentrancy {
		t.Errorf("expected reentrancy-eth detector to surface in findings: %+v", got)
	}
	if !sawSecondZeroCheckInstance {
		t.Errorf("expected the second missing-zero-check element (line 57) to surface: %+v", got)
	}
}

func TestParseSlither_IDsAreStableAndUnique(t *testing.T) {
	got, err := parseSlither("slither", slitherSampleJSON, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	seen := map[string]bool{}
	for _, f := range got {
		if f.ID == "" {
			t.Errorf("finding has empty ID: %+v", f)
		}
		if seen[f.ID] {
			t.Errorf("duplicate finding ID %q across %d findings", f.ID, len(got))
		}
		seen[f.ID] = true
	}
}

func TestParseSlither_EmptyStdout(t *testing.T) {
	got, err := parseSlither("slither", "", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("expected zero findings on empty input, got %+v", got)
	}
}

func TestParseSlither_NoJSONFallsThrough(t *testing.T) {
	got, err := parseSlither("slither", "slither: scanning...\n", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("expected zero findings on prose-only stdout, got %+v", got)
	}
}

func TestParseSlither_MalformedJSON(t *testing.T) {
	_, err := parseSlither("slither", `{"results": "not an object"}`, "")
	if err == nil {
		t.Fatal("expected JSON unmarshal error for results being a string")
	}
	if !strings.Contains(err.Error(), "slither json") {
		t.Errorf("error should be wrapped with 'slither json' context, got %v", err)
	}
}

func TestParseSlither_PrependedBanner(t *testing.T) {
	// slither prints log lines + a Python deprecation warning before the
	// JSON payload in some configurations. The parser must extract the
	// balanced object regardless of the banner.
	input := "INFO:Detectors:\nrunning detectors...\n" + slitherSampleJSON
	got, err := parseSlither("slither", input, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) == 0 {
		t.Fatalf("expected findings extracted past the banner, got none")
	}
}

func TestParseSlither_ReentrancyFixtureAndShortFilenameFallback(t *testing.T) {
	fixturePath := filepath.Join("..", "..", "tests", "fixtures", "contracts", "reentrancy.sol")
	srcBytes, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatalf("read reentrancy.sol fixture (%s): %v", fixturePath, err)
	}
	src := string(srcBytes)
	if !strings.Contains(src, "contract ReentrancyVault") {
		t.Fatalf("reentrancy.sol missing ReentrancyVault contract declaration")
	}
	callIdx := strings.Index(src, ".call{value: bal}")
	zeroIdx := strings.Index(src, "balances[msg.sender] = 0")
	if callIdx < 0 || zeroIdx < 0 || callIdx >= zeroIdx {
		t.Fatalf("reentrancy.sol must perform external call before zeroing balance (callIdx=%d zeroIdx=%d)", callIdx, zeroIdx)
	}

	reentrancyReport := `{
	  "success": true,
	  "error": null,
	  "results": {
	    "detectors": [
	      {
	        "check": "reentrancy-eth",
	        "impact": "High",
	        "confidence": "Medium",
	        "description": "Reentrancy in ReentrancyVault.withdrawAll() (tests/fixtures/contracts/reentrancy.sol#29-35)",
	        "elements": [
	          {
	            "type": "function",
	            "name": "withdrawAll",
	            "source_mapping": {
	              "filename_short": "tests/fixtures/contracts/reentrancy.sol",
	              "lines": [29, 30, 31, 32, 33, 34, 35]
	            }
	          }
	        ]
	      },
	      {
	        "check": "arbitrary-send-eth",
	        "impact": "High",
	        "confidence": "",
	        "description": "ReentrancyVault.sweep(address) sends eth to arbitrary user",
	        "elements": [
	          {
	            "type": "function",
	            "name": "sweep",
	            "source_mapping": {
	              "filename_relative": "tests/fixtures/contracts/reentrancy.sol",
	              "lines": [38, 39, 40, 41]
	            }
	          }
	        ]
	      }
	    ]
	  }
	}`

	findings, err := parseSlither("slither", reentrancyReport, "")
	if err != nil {
		t.Fatalf("parseSlither(reentrancyReport): %v", err)
	}
	if len(findings) != 2 {
		t.Fatalf("len(findings) = %d, want 2: %+v", len(findings), findings)
	}
	if findings[0].File != "tests/fixtures/contracts/reentrancy.sol" || findings[0].Line != 29 || findings[0].Severity != SevHigh {
		t.Errorf("findings[0] = %+v, want file=tests/fixtures/contracts/reentrancy.sol line=29 severity=high", findings[0])
	}
	if findings[1].Title != "arbitrary-send-eth" {
		t.Errorf("findings[1].Title = %q, want bare check name when confidence is empty", findings[1].Title)
	}
}

func TestResolveToolSpec_SlitherDefaults(t *testing.T) {
	got := ResolveToolSpec(ToolSpec{ID: "slither"})
	if got.Cmd != "slither" {
		t.Errorf("expected default cmd 'slither', got %q", got.Cmd)
	}
	if got.Adapter != "slither" {
		t.Errorf("expected default adapter 'slither', got %q", got.Adapter)
	}
	if len(got.Args) < 3 || got.Args[0] != "." || got.Args[1] != "--json" || got.Args[2] != "-" {
		t.Errorf("unexpected default args: %v", got.Args)
	}
	if !got.ContinueOnFailure {
		t.Errorf("slither exits 255 on findings; ContinueOnFailure should be true (got false)")
	}
}

func TestKnownBuiltinTools_IncludesSlither(t *testing.T) {
	tools := KnownBuiltinTools()
	for _, name := range tools {
		if name == "slither" {
			return
		}
	}
	t.Fatalf("slither missing from KnownBuiltinTools: %v", tools)
}
