package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"

	"github.com/multica-ai/multica/server/internal/usageevidence"
)

func main() {
	mode := flag.String("mode", "corpus", "evidence mode: corpus or canary")
	manifestPath := flag.String("manifest", "internal/usagev2/testdata/evidence_manifest.json", "fixed corpus manifest")
	inputPath := flag.String("input", "", "real canary JSON input; empty produces N/A")
	flag.Parse()

	manifest, raw, err := usageevidence.LoadManifest(*manifestPath)
	if err != nil {
		fail(err)
	}
	manifestSHA := usageevidence.ManifestSHA(raw)
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	switch *mode {
	case "corpus":
		summary, err := usageevidence.Corpus(context.Background(), manifest)
		if err != nil {
			fail(err)
		}
		summary.ManifestSHA256 = manifestSHA
		if err := encoder.Encode(summary); err != nil {
			fail(err)
		}
		if !summary.Pass {
			os.Exit(1)
		}
	case "canary":
		input, err := usageevidence.ReadCanary(*inputPath)
		if err != nil {
			fail(err)
		}
		summary := usageevidence.EvaluateCanary(manifest, manifestSHA, input)
		if err := encoder.Encode(summary); err != nil {
			fail(err)
		}
		if !summary.Pass {
			os.Exit(2)
		}
	default:
		fail(fmt.Errorf("unknown evidence mode %q", *mode))
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, err)
	os.Exit(1)
}
