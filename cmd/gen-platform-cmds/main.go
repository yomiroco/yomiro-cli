package main

import (
	"fmt"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"
)

func main() {
	if len(os.Args) != 4 {
		fmt.Fprintln(os.Stderr, "usage: gen-platform-cmds <oapi.yaml> <openapi.json> <output-dir>")
		os.Exit(2)
	}
	includeTags, err := LoadIncludeTags(os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, "load include-tags:", err)
		os.Exit(1)
	}
	groups, err := Walk(os.Args[2])
	if err != nil {
		fmt.Fprintln(os.Stderr, "walk:", err)
		os.Exit(1)
	}
	outDir := os.Args[3]
	// The client.gen.go lives one dir up from the platform-cmds output dir
	// (.../platform/generated and .../platform/client/client.gen.go).
	clientFile := filepath.Join(filepath.Dir(outDir), "client", "client.gen.go")
	methods, err := LoadClientMethods(clientFile)
	if err != nil {
		fmt.Fprintln(os.Stderr, "load client methods:", err)
		os.Exit(1)
	}
	// Start from an empty tree so a tag dropped from include-tags loses its file.
	stale, err := filepath.Glob(filepath.Join(outDir, "*.gen.go"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "list generated files:", err)
		os.Exit(1)
	}
	for _, f := range stale {
		if err := os.Remove(f); err != nil {
			fmt.Fprintln(os.Stderr, "remove", f, ":", err)
			os.Exit(1)
		}
	}
	for tag, ops := range groups {
		if !includeTags[tag] {
			continue
		}
		if err := EmitGroup(tag, ops, methods, outDir); err != nil {
			fmt.Fprintln(os.Stderr, "emit", tag, ":", err)
			os.Exit(1)
		}
		fmt.Printf("emitted %s (%d operations)\n", tag, len(ops))
	}
}

// LoadIncludeTags reads output-options.include-tags from the oapi-codegen config.
func LoadIncludeTags(path string) (map[string]bool, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cfg struct {
		OutputOptions struct {
			IncludeTags []string `yaml:"include-tags"`
		} `yaml:"output-options"`
	}
	if err := yaml.Unmarshal(b, &cfg); err != nil {
		return nil, err
	}
	if len(cfg.OutputOptions.IncludeTags) == 0 {
		return nil, fmt.Errorf("%s: output-options.include-tags is empty", path)
	}
	tags := make(map[string]bool, len(cfg.OutputOptions.IncludeTags))
	for _, t := range cfg.OutputOptions.IncludeTags {
		tags[t] = true
	}
	return tags, nil
}
