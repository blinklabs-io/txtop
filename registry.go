// Copyright 2025 Blink Labs Software
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	lcommon "github.com/blinklabs-io/gouroboros/ledger/common"
)

const (
	// defaultRegistryURL is a tarball of the CRFA offchain data registry.
	defaultRegistryURL = "https://codeload.github.com/Cardano-Fans/" +
		"crfa-offchain-data-registry/tar.gz/refs/heads/main"
	// registryDisabled as the registry URL turns the registry off.
	registryDisabled = "none"
	registryTimeout  = 30 * time.Second
	// The registry is about 1.6 MiB of JSON; these bounds only stop a wrong
	// URL from exhausting memory.
	registryMaxArchiveBytes = 64 << 20
	registryMaxEntryBytes   = 8 << 20
	scriptHashHexLen        = 56
	// registryFallbackIcon marks a registry project with no icon in
	// registryIcons.
	registryFallbackIcon = "📜"
)

// registryIcons maps a normalized registry project name (see
// normalizeProjectName) to its display icon. Projects absent from this map
// are shown with registryFallbackIcon and their registry name.
var registryIcons = map[string]string{
	"adahandle":        "💲",
	"dexhunter":        "🏹",
	"dripdropz":        "🚰",
	"indigoprotocol":   "👁️ ", // space because it's only 1 char wide
	"jpgstore":         "🦛",
	"liqwidfinance":    "💧",
	"minswap":          "🐱",
	"optimfinance":     "🅾️",
	"splashprotocol":   "💦",
	"strikefinance":    "⚡",
	"sundaeswap":       "🍨",
	"vyfinance":        "🔵",
	"wingriders":       "🦸",
	"aadafinance":      "🏦",
	"axo":              "🪓",
	"charli3":          "🔮",
	"cherrylend":       "🍒",
	"coinecta":         "🚀",
	"cswap":            "🔄",
	"djed":             "🪙",
	"fluidtokens":      "🌊",
	"geniusyield":      "🧞",
	"hydra":            "🐉",
	"lendingpond":      "🐸",
	"meld":             "🤝",
	"muesliswap":       "🥣",
	"orcfax":           "🦊",
	"singularitynet":   "🤖",
	"spectrumfinance":  "🌈",
	"teddyswap":        "🧸",
	"usdm":             "💵",
	"worldmobiletoken": "📱",
}

// registryEntry is the dApp a script hash or address belongs to.
type registryEntry struct {
	Name string
	Icon string
}

// Registry resolves script hashes and contract addresses to the dApp that owns
// them, using the CRFA offchain data registry.
type Registry struct {
	scripts   map[string]registryEntry
	addresses map[string]registryEntry
}

var activeRegistry atomic.Pointer[Registry]

type registryDApp struct {
	ProjectName string           `json:"projectName"`
	Scripts     []registryScript `json:"scripts"`
}

type registryScript struct {
	Versions []registryScriptVersion `json:"versions"`
}

type registryScriptVersion struct {
	ScriptHash      string `json:"scriptHash"`
	ContractAddress string `json:"contractAddress"`
}

// normalizeProjectName lowercases a project name and drops every character
// that is not a letter or digit, so "jpg.store" and "JPG Store" compare equal.
func normalizeProjectName(name string) string {
	var sb strings.Builder
	for _, r := range strings.ToLower(name) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			sb.WriteRune(r)
		}
	}
	return sb.String()
}

func newRegistryEntry(projectName string) registryEntry {
	icon, ok := registryIcons[normalizeProjectName(projectName)]
	if !ok {
		icon = registryFallbackIcon
	}
	return registryEntry{Name: projectName, Icon: icon}
}

// isScriptHashHex reports whether s is a 28-byte hash in lowercase hex. The
// registry also holds longer values in its scriptHash field that are not
// script hashes.
func isScriptHashHex(s string) bool {
	if len(s) != scriptHashHexLen {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// ParseRegistry builds a Registry from a gzipped tarball of the registry
// repository, reading every JSON file under its dApps directory. A file that
// does not parse is skipped. The first project to claim a script hash or
// address keeps it.
func ParseRegistry(r io.Reader) (*Registry, error) {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return nil, fmt.Errorf("opening registry archive: %w", err)
	}
	defer gz.Close()
	tr := tar.NewReader(io.LimitReader(gz, registryMaxArchiveBytes))
	reg := &Registry{
		scripts:   make(map[string]registryEntry),
		addresses: make(map[string]registryEntry),
	}
	files := 0
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("reading registry archive: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg ||
			path.Base(path.Dir(hdr.Name)) != "dApps" ||
			path.Ext(hdr.Name) != ".json" {
			continue
		}
		body, err := io.ReadAll(io.LimitReader(tr, registryMaxEntryBytes))
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", hdr.Name, err)
		}
		var dapp registryDApp
		if err := json.Unmarshal(body, &dapp); err != nil ||
			dapp.ProjectName == "" {
			continue
		}
		files++
		reg.add(dapp)
	}
	if files == 0 {
		return nil, errors.New("registry archive has no dApp files")
	}
	return reg, nil
}

func (r *Registry) add(dapp registryDApp) {
	entry := newRegistryEntry(dapp.ProjectName)
	for _, script := range dapp.Scripts {
		for _, v := range script.Versions {
			hash := strings.ToLower(v.ScriptHash)
			if isScriptHashHex(hash) {
				if _, ok := r.scripts[hash]; !ok {
					r.scripts[hash] = entry
				}
			}
			if v.ContractAddress != "" {
				if _, ok := r.addresses[v.ContractAddress]; !ok {
					r.addresses[v.ContractAddress] = entry
				}
			}
		}
	}
}

// Lookup returns the dApp that owns addr. A script payment credential is
// matched first, so every address built on a script is found whatever its
// staking part; the full address is matched second.
func (r *Registry) Lookup(addr lcommon.Address) (registryEntry, bool) {
	if r == nil {
		return registryEntry{}, false
	}
	if t := addr.Type(); t < lcommon.AddressTypeByron &&
		t&lcommon.AddressTypeScriptBit != 0 {
		hash := addr.PaymentKeyHash()
		if entry, ok := r.scripts[hex.EncodeToString(hash[:])]; ok {
			return entry, true
		}
	}
	entry, ok := r.addresses[addr.String()]
	return entry, ok
}

// FetchRegistry downloads and parses the registry tarball at url.
func FetchRegistry(ctx context.Context, url string) (*Registry, error) {
	reg, _, err := fetchRegistryArchive(ctx, url)
	return reg, err
}

// fetchRegistryArchive is FetchRegistry that also returns the raw archive so
// it can be cached.
func fetchRegistryArchive(
	ctx context.Context,
	url string,
) (*Registry, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, registryTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("building registry request: %w", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("fetching registry: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("fetching registry: %s", resp.Status)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, registryMaxArchiveBytes))
	if err != nil {
		return nil, nil, fmt.Errorf("fetching registry: %w", err)
	}
	reg, err := ParseRegistry(bytes.NewReader(raw))
	if err != nil {
		return nil, nil, err
	}
	return reg, raw, nil
}

func registryCachePath() (string, error) {
	dir, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "txtop", "crfa-registry.tar.gz"), nil
}

// LoadRegistry fetches the registry from url and caches the archive on disk.
// When the fetch fails it falls back to the cached archive, so lookups keep
// working offline; the fetch error is returned only if there is no cache.
func LoadRegistry(ctx context.Context, url string) (*Registry, error) {
	reg, raw, err := fetchRegistryArchive(ctx, url)
	cachePath, cacheErr := registryCachePath()
	if err == nil {
		if cacheErr == nil {
			if mkErr := os.MkdirAll(filepath.Dir(cachePath), 0o700); mkErr == nil {
				if wErr := os.WriteFile(cachePath, raw, 0o600); wErr != nil {
					slog.Warn("Failed to cache CRFA registry", "error", wErr)
				}
			}
		}
		return reg, nil
	}
	if cacheErr != nil {
		return nil, err
	}
	f, openErr := os.Open(filepath.Clean(cachePath))
	if openErr != nil {
		return nil, err
	}
	defer f.Close()
	cached, parseErr := ParseRegistry(f)
	if parseErr != nil {
		return nil, err
	}
	slog.Warn("Using cached CRFA registry", "fetch_error", err)
	return cached, nil
}

// registryFromAddress returns the registry match for an output address.
func registryFromAddress(addr lcommon.Address) (registryEntry, bool) {
	return activeRegistry.Load().Lookup(addr)
}
