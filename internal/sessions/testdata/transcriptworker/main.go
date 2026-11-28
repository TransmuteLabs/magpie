package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"

	sdk "github.com/yetone/magpie/pkg/extension"
)

type fixtureRow struct {
	Title string `json:"title"`
	Cwd   string `json:"cwd"`
	At    string `json:"at"`
	Cut   bool   `json:"cut"`
	Role  string `json:"role"`
	Kind  string `json:"kind"`
	Name  string `json:"name"`
	Text  string `json:"text"`
	Model string `json:"model"`
}

func main() {
	raw, err := os.ReadFile(sdk.ManifestFile)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	var manifest sdk.Manifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	module := sdk.Module{
		Manifest: manifest,
		Handlers: map[string]sdk.Handler{
			sdk.MethodSessionSourceRead: func(_ context.Context, call sdk.Call, _ *sdk.Stream) (any, error) {
				request, err := sdk.DecodeSessionSourceRequest(manifest, call.Params)
				if err != nil {
					return nil, err
				}
				if len(request.Documents) == 0 {
					return nil, errors.New("missing session document")
				}
				title, cwd, at := "Delegated fixture", "/work/delegated", "2026-11-12T12:00:00Z"
				parts := []sdk.SessionSourcePart{}
				cut := false
				for _, line := range bytes.Split(request.Documents[0].Body, []byte("\n")) {
					line = bytes.TrimSpace(line)
					if len(line) == 0 {
						continue
					}
					var row fixtureRow
					if err := json.Unmarshal(line, &row); err != nil {
						return nil, err
					}
					if row.Title != "" {
						title = row.Title
					}
					if row.Cwd != "" {
						cwd = row.Cwd
					}
					if row.At != "" {
						at = row.At
					}
					if row.Cut {
						cut = true
					}
					if row.Role != "" {
						kind := row.Kind
						if kind == "" {
							kind = "text"
						}
						parts = append(parts, sdk.SessionSourcePart{
							Role:  row.Role,
							Kind:  kind,
							Name:  row.Name,
							Text:  row.Text,
							Model: row.Model,
						})
					}
				}
				if request.Mode == "summary" {
					return sdk.SessionSourceReadResult{
						Mode:      request.Mode,
						SessionID: request.Locator.SessionID,
						Summary: &sdk.SessionSourceSummary{
							Title: title,
							Cwd:   cwd,
							Start: at,
							Last:  at,
						},
					}, nil
				}
				return sdk.SessionSourceReadResult{
					Mode:      request.Mode,
					SessionID: request.Locator.SessionID,
					Parts:     parts,
					Cut:       cut,
				}, nil
			},
		},
	}
	if err := sdk.Serve(context.Background(), os.Stdin, os.Stdout, module); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(3)
	}
}
