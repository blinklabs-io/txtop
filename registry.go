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
	"github.com/rivo/tview"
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
	"lenfi":            "🏦",
	"axo":              "🪓",
	"charli3":          "🔮",
	"cherrylend":       "🍒",
	"coinecta":         "🚀",
	"cswapdex":         "🔄",
	"djedstablecoin":   "🪙",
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
	// The name reaches a tview text view with dynamic colors on, so strip
	// markup and line breaks that would restyle the screen.
	name := tview.Escape(strings.Join(strings.Fields(projectName), " "))
	return registryEntry{Name: name, Icon: icon}
}

// paymentScriptHash returns the payment script hash held in a registry
// scriptHash value. Most values are the 28-byte hash in hex; some are that hash
// followed by a second 28-byte hash (the staking script) and are reduced to
// the first. Other lengths are not script hashes and return false.
func paymentScriptHash(s string) (string, bool) {
	s = strings.ToLower(s)
	if len(s) != scriptHashHexLen && len(s) != 2*scriptHashHexLen {
		return "", false
	}
	s = s[:scriptHashHexLen]
	if _, err := hex.DecodeString(s); err != nil {
		return "", false
	}
	return s, true
}

var errArchiveTooLarge = errors.New("registry archive exceeds size limit")

// boundedReader reads at most limit bytes and then fails with
// errArchiveTooLarge if more data follows. io.LimitReader would report io.EOF
// there, which a tar reader accepts as the end of a complete archive.
type boundedReader struct {
	r    io.Reader
	left int64
}

func (b *boundedReader) Read(p []byte) (int, error) {
	if b.left <= 0 {
		var one [1]byte
		n, err := b.r.Read(one[:])
		if n > 0 {
			return 0, errArchiveTooLarge
		}
		return 0, err
	}
	if int64(len(p)) > b.left {
		p = p[:b.left]
	}
	n, err := b.r.Read(p)
	b.left -= int64(n)
	return n, err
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
	bounded := &boundedReader{r: gz, left: registryMaxArchiveBytes}
	tr := tar.NewReader(bounded)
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
	// The tar end marker can arrive before gzip has checked its trailer.
	if _, err := io.Copy(io.Discard, bounded); err != nil {
		return nil, fmt.Errorf("reading registry archive: %w", err)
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
			if hash, ok := paymentScriptHash(v.ScriptHash); ok {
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

// writeFileAtomic replaces path with data through a temporary file, so a
// failed write leaves the previous file intact.
func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".crfa-registry-*")
	if err != nil {
		return err
	}
	_, err = tmp.Write(data)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
	}
	return err
}

// LoadRegistry fetches the registry from url and caches the archive on disk.
// When the fetch fails it falls back to the cached archive, so lookups keep
// working offline; the fetch error is returned only if there is no cache.
func LoadRegistry(ctx context.Context, url string) (*Registry, error) {
	reg, raw, err := fetchRegistryArchive(ctx, url)
	cachePath, cacheErr := registryCachePath()
	if err == nil {
		if cacheErr == nil {
			if wErr := writeFileAtomic(cachePath, raw); wErr != nil {
				slog.Warn("Failed to cache CRFA registry", "error", wErr)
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

// iconFromAddresses returns the icon for a transaction's output addresses.
// A built-in match on any output wins over registry matches; within a kind the
// last matching output wins. registryIcon and registryName are set only when
// the registry supplied the icon.
func iconFromAddresses(
	addrs []lcommon.Address,
) (icon, matched, registryIcon, registryName string) {
	var rIcon, rAddr, rName string
	for _, a := range addrs {
		addr := a.String()
		if i := iconFromOutputAddress(addr); i != "" {
			icon, matched = i, addr
		} else if entry, ok := registryFromAddress(a); ok {
			rIcon, rAddr, rName = entry.Icon, addr, entry.Name
		}
	}
	if icon == "" && rIcon != "" {
		return rIcon, rAddr, rIcon, rName
	}
	return icon, matched, "", ""
}

// resolveProtocolLabel names the protocol for icon. A registry match supplies
// its project name when txtop has no label for the icon, or only the generic
// one.
func resolveProtocolLabel(icon, registryIcon, registryName string) string {
	label := protocolLabelForIcon(icon)
	if registryName != "" && icon == registryIcon &&
		(label == "" || icon == registryFallbackIcon) {
		return registryName
	}
	return label
}
