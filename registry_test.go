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
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	lcommon "github.com/blinklabs-io/gouroboros/ledger/common"
)

const (
	registryTestScriptAddr = "addr1wxt2d5z2cxpaxj0jwlcqmyav08lpwrwwxacna2dyj0melqgugxgdz"
	registryTestOtherAddr  = "addr1w9qlcn8s6lngj9p533vqx2dvm2nrtyv3j7p2hqy65zvyn0ck0gj25"
)

func registryTestTarball(t *testing.T, files map[string]string) *bytes.Reader {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		hdr := &tar.Header{
			Name:     name,
			Typeflag: tar.TypeReg,
			Mode:     0o644,
			Size:     int64(len(body)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return bytes.NewReader(buf.Bytes())
}

func mustAddress(t *testing.T, s string) lcommon.Address {
	t.Helper()
	addr, err := lcommon.NewAddress(s)
	if err != nil {
		t.Fatal(err)
	}
	return addr
}

func TestNormalizeProjectName(t *testing.T) {
	for in, want := range map[string]string{
		"jpg.store":       "jpgstore",
		"Indigo Protocol": "indigoprotocol",
		"ADA Handle":      "adahandle",
		"":                "",
	} {
		if got := normalizeProjectName(in); got != want {
			t.Errorf("normalizeProjectName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseRegistryAndLookup(t *testing.T) {
	scriptAddr := mustAddress(t, registryTestScriptAddr)
	hash := scriptAddr.PaymentKeyHash()
	otherAddr := mustAddress(t, registryTestOtherAddr)
	files := map[string]string{
		"reg-main/dApps/Minswap.json": fmt.Sprintf(
			`{"projectName":"Minswap","scripts":[{"versions":[`+
				`{"scriptHash":%q}]}]}`,
			hex.EncodeToString(hash[:]),
		),
		"reg-main/dApps/Unmapped.json": fmt.Sprintf(
			`{"projectName":"Some Project","scripts":[{"versions":[`+
				`{"contractAddress":%q,"scriptHash":"abcd"}]}]}`,
			registryTestOtherAddr,
		),
		"reg-main/dApps/Broken.json":     `{not json`,
		"reg-main/other/Minswap.json":    `{"projectName":"Wrong"}`,
		"reg-main/dApps/notes.md":        `ignored`,
		"reg-main/dApps/NoName.json":     `{"scripts":[]}`,
		"reg-main/dapp-schema.json":      `{}`,
		"reg-main/dApps/nested/Foo.json": `{"projectName":"Nested"}`,
	}
	reg, err := ParseRegistry(registryTestTarball(t, files))
	if err != nil {
		t.Fatal(err)
	}
	if len(reg.scripts) != 1 {
		t.Errorf("got %d scripts, want 1 (short scriptHash must be skipped)",
			len(reg.scripts))
	}

	entry, ok := reg.Lookup(scriptAddr)
	if !ok || entry.Name != "Minswap" || entry.Icon != "🐱" {
		t.Errorf("script lookup = %+v, %v", entry, ok)
	}
	entry, ok = reg.Lookup(otherAddr)
	if !ok || entry.Name != "Some Project" || entry.Icon != registryFallbackIcon {
		t.Errorf("address lookup = %+v, %v", entry, ok)
	}
	unknown := mustAddress(t, "addr1wxr2a8htmzuhj39y2gq7ftkpxv98y2g67tg8zezthgq4jkg0a4ul4")
	if _, ok := reg.Lookup(unknown); ok {
		t.Error("unknown address matched")
	}
}

func TestParseRegistryRejectsBadArchives(t *testing.T) {
	if _, err := ParseRegistry(bytes.NewReader([]byte("not gzip"))); err == nil {
		t.Error("expected error for non-gzip input")
	}
	empty := registryTestTarball(t, map[string]string{"reg/README.md": "x"})
	if _, err := ParseRegistry(empty); err == nil {
		t.Error("expected error for archive without dApp files")
	}
}

func TestLookupNilRegistry(t *testing.T) {
	var reg *Registry
	if _, ok := reg.Lookup(mustAddress(t, registryTestScriptAddr)); ok {
		t.Error("nil registry matched")
	}
}

func TestRegistryIconsAreUnique(t *testing.T) {
	seen := map[string]string{registryFallbackIcon: "fallback"}
	for name, icon := range registryIcons {
		key := strings.TrimSpace(icon)
		if prev, ok := seen[key]; ok {
			t.Errorf("%s reuses icon %s of %s", name, icon, prev)
		}
		seen[key] = name
	}
}

func TestLoadRegistryFallsBackToCache(t *testing.T) {
	cacheHome := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cacheHome)
	t.Setenv("HOME", cacheHome)
	archive := registryTestTarball(t, map[string]string{
		"reg/dApps/Minswap.json": `{"projectName":"Minswap"}`,
	})
	raw := new(bytes.Buffer)
	if _, err := raw.ReadFrom(archive); err != nil {
		t.Fatal(err)
	}
	path, err := registryCachePath()
	if err != nil {
		t.Skip("no user cache dir")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	reg, err := LoadRegistry(context.Background(), srv.URL)
	if err != nil || reg == nil {
		t.Fatalf("expected cached registry, got %v", err)
	}
}
