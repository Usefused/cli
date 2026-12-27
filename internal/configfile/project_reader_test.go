package configfile

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// writeProjectFile creates a parent directory and writes a fixture file inside a temporary project root.
func writeProjectFile(t *testing.T, root, relPath, content string) string {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return full
}

// TestDiscoverProjectEntriesSeparatesRootsAndHelpers verifies apps, services, and helper modules are classified deterministically.
func TestDiscoverProjectEntriesSeparatesRootsAndHelpers(t *testing.T) {
	root := t.TempDir()
	writeProjectFile(t, root, "fused/apps/billing.ts", `import { app } from "@fused/unified-app";
import { formatTotal } from "../lib/format";
export default app("billing", { version: "1.0.0", team: "payments" }, () => ({ formatTotal }));
`)
	writeProjectFile(t, root, "fused/apps/helper.ts", `export const answer = 42;
// export default app("commented-out", { version: "1.0.0" }, () => ({}));
`)
	writeProjectFile(t, root, "fused/services/crm.ts", `import { service } from "@fused/services";
export default service("crm", { version: "2.0.0" }, () => ({}));
`)
	writeProjectFile(t, root, "fused/services/shared.ts", `export const sharedFlag = true;
`)
	writeProjectFile(t, root, "fused/lib/format.ts", `export function formatTotal(n: number) { return String(n); }
`)
	writeProjectFile(t, root, "fused/lib/unused.ts", `export const neverIncluded = "secret";
`)
	writeProjectFile(t, root, "fused/generated/crm.d.ts", `export type CrmClient = {};
`)
	writeProjectFile(t, root, "fused/contracts.lock.json", `{"version":1,"services":{},"apps":{}}`+"\n")

	projects, err := DiscoverProjectEntries(root)
	if err != nil {
		t.Fatalf("DiscoverProjectEntries() error = %v", err)
	}
	// Only the app root and service root should become standalone entries; helpers must be skipped.
	if len(projects) != 2 {
		t.Fatalf("got %d projects, want 2: %#v", len(projects), projects)
	}
	appProj := projects[0]
	if appProj.Meta.Kind != ProjectRootApp || appProj.Meta.Name != "billing" || appProj.Meta.Version != "1.0.0" || appProj.Meta.Team != "payments" {
		t.Fatalf("unexpected app meta: %#v", appProj.Meta)
	}
	// Only reachable files are included in the envelope, sorted by path; unused and generated files stay excluded.
	if len(appProj.Envelope.Files) != 2 || appProj.Envelope.Files[0].Path != "fused/apps/billing.ts" || appProj.Envelope.Files[1].Path != "fused/lib/format.ts" {
		t.Fatalf("unexpected app files: %#v", appProj.Envelope.Files)
	}
	if appProj.Envelope.Version != ProjectEnvelopeVersion || !strings.HasPrefix(appProj.Envelope.LockDigest, "sha256:") || !strings.HasPrefix(appProj.Envelope.SourceHash, "sha256:") {
		t.Fatalf("incomplete envelope digests: %#v", appProj.Envelope)
	}
	svcProj := projects[1]
	if svcProj.Meta.Kind != ProjectRootService || svcProj.Meta.Name != "crm" || svcProj.Meta.Version != "2.0.0" {
		t.Fatalf("unexpected service meta: %#v", svcProj.Meta)
	}
}

// TestProjectReaderRejectsUnsafeImportsAndCycles ensures non-executing graph checks block escapes, externals, dynamic imports, and cycles.
func TestProjectReaderRejectsUnsafeImportsAndCycles(t *testing.T) {
	cases := []struct {
		name    string
		files   map[string]string
		wantErr string
	}{
		{
			name: "dynamic import",
			files: map[string]string{
				"fused/apps/a.ts": `import { app } from "@fused/unified-app"; export default app("a", { version: "1.0.0" }, () => import("./b"));`,
			},
			wantErr: "dynamic import()",
		},
		{
			name: "escape above root",
			files: map[string]string{
				"fused/apps/a.ts": `import { x } from "../../../outside"; export default app("a", { version: "1.0.0" }, () => x);`,
			},
			wantErr: "escapes project root",
		},
		{
			name: "absolute import path",
			files: map[string]string{
				"fused/apps/a.ts": `import { x } from "/etc/passwd"; export default app("a", { version: "1.0.0" }, () => x);`,
			},
			wantErr: "absolute import path",
		},
		{
			name: "disallowed npm package",
			files: map[string]string{
				"fused/apps/a.ts": `import lodash from "lodash"; export default app("a", { version: "1.0.0" }, () => lodash);`,
			},
			wantErr: "disallowed external import",
		},
		{
			name: "unexpected extension",
			files: map[string]string{
				"fused/apps/a.ts":   `import x from "./raw.js"; export default app("a", { version: "1.0.0" }, () => x);`,
				"fused/apps/raw.js": `export default 1;`,
			},
			wantErr: "unexpected extension",
		},
		{
			name: "import cycle",
			files: map[string]string{
				"fused/apps/a.ts": `import { b } from "../lib/b"; export default app("a", { version: "1.0.0" }, () => b);`,
				"fused/lib/b.ts":  `import { c } from "./c"; export const b = c;`,
				"fused/lib/c.ts":  `import { b } from "./b"; export const c = b;`,
			},
			wantErr: "import cycle",
		},
		{
			name: "excluded generated import",
			files: map[string]string{
				"fused/apps/a.ts":          `import type { X } from "../generated/crm"; export default app("a", { version: "1.0.0" }, () => ({}));`,
				"fused/generated/crm.d.ts": `export type X = string;`,
			},
			wantErr: "excluded path",
		},
		{
			name: "excluded node_modules import",
			files: map[string]string{
				"fused/apps/a.ts": `import { x } from "../../node_modules/pkg/index.ts"; export default app("a", { version: "1.0.0" }, () => x);`,
			},
			wantErr: "excluded path",
		},
		{
			name: "retired v1 buildUnifiedApp",
			files: map[string]string{
				"fused/apps/a.ts": `export default buildUnifiedApp({ config: { name: "a" } });`,
			},
			wantErr: "no longer supported",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			for rel, content := range tc.files {
				writeProjectFile(t, root, rel, content)
			}
			_, err := ReadProjectFromEntry(root, filepath.Join(root, "fused/apps/a.ts"))
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

// TestProjectReaderAllowsPinnedExternals verifies only the exact pinned Fused and zod modules pass external checks.
func TestProjectReaderAllowsPinnedExternals(t *testing.T) {
	root := t.TempDir()
	writeProjectFile(t, root, "fused/apps/ok.ts", `
import { app } from "@fused/unified-app";
import { defineServiceSource } from "@fused/services";
import { z } from "zod";
import { z as zm } from "zod/mini";
export const src = defineServiceSource("crm", { from: { kind: "openapi", location: "./crm.json" } });
export default app("ok", { version: "1.0.0" }, () => ({ z, zm }));
`)
	proj, err := ReadProjectFromEntry(root, filepath.Join(root, "fused/apps/ok.ts"))
	if err != nil {
		t.Fatalf("expected pinned externals to succeed, got %v", err)
	}
	if len(proj.Envelope.Files) != 1 {
		t.Fatalf("expected 1 file, got %d", len(proj.Envelope.Files))
	}
}

// TestProjectReaderRejectsSymlinks ensures symlinked source files cannot leak host files outside the project root.
func TestProjectReaderRejectsSymlinks(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret.ts")
	if err := os.WriteFile(outside, []byte(`export const leaked = true;`), 0o600); err != nil {
		t.Fatal(err)
	}
	writeProjectFile(t, root, "fused/apps/a.ts", `import { leaked } from "../lib/link"; export default app("a", { version: "1.0.0" }, () => leaked);`)
	if err := os.MkdirAll(filepath.Join(root, "fused/lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "fused/lib/link.ts")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, err := ReadProjectFromEntry(root, filepath.Join(root, "fused/apps/a.ts")); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected symlink rejection, got %v", err)
	}
}

// TestProjectReaderEnforcesByteLimit ensures envelopes exceeding the 256 KiB Engine cap fail locally.
func TestProjectReaderEnforcesByteLimit(t *testing.T) {
	root := t.TempDir()
	oversize := "export const big = `" + strings.Repeat("x", MaxProjectTotalBytes) + "`;\n"
	writeProjectFile(t, root, "fused/apps/a.ts", `import { big } from "../lib/big"; export default app("a", { version: "1.0.0" }, () => big);`)
	writeProjectFile(t, root, "fused/lib/big.ts", oversize)
	if _, err := ReadProjectFromEntry(root, filepath.Join(root, "fused/apps/a.ts")); err == nil || !strings.Contains(err.Error(), "maximum aggregate size") {
		t.Fatalf("expected size cap error, got %v", err)
	}
}

// TestProjectSourceHashChangesOnFileMutationAndTracksLockSeparately verifies source-file edits
// invalidate the canonical source-set digest while lockfile edits mutate the sibling LockDigest field.
func TestProjectSourceHashChangesOnFileMutationAndTracksLockSeparately(t *testing.T) {
	root := t.TempDir()
	writeProjectFile(t, root, "fused/apps/a.ts", `export default app("a", { version: "1.0.0" }, () => ({ v: 1 }));`)
	writeProjectFile(t, root, "fused/contracts.lock.json", `{"version":1,"services":{},"apps":{}}`)
	first, err := ReadProjectFromEntry(root, filepath.Join(root, "fused/apps/a.ts"))
	if err != nil {
		t.Fatal(err)
	}
	writeProjectFile(t, root, "fused/contracts.lock.json", `{"version":1,"services":{"crm":{"version":"v2"}},"apps":{}}`)
	lockChanged, err := ReadProjectFromEntry(root, filepath.Join(root, "fused/apps/a.ts"))
	// Lock changes travel in LockDigest so the canonical source-set SourceHash remains aligned with TS/Engine.
	if err != nil || lockChanged.Envelope.LockDigest == first.Envelope.LockDigest {
		t.Fatalf("lock change must alter LockDigest: err=%v first=%q got=%q", err, first.Envelope.LockDigest, lockChanged.Envelope.LockDigest)
	}
	if lockChanged.Envelope.SourceHash != first.Envelope.SourceHash {
		t.Fatalf("lock change must not alter canonical SourceHash: first=%q got=%q", first.Envelope.SourceHash, lockChanged.Envelope.SourceHash)
	}
	writeProjectFile(t, root, "fused/apps/a.ts", `export default app("a", { version: "1.0.0" }, () => ({ v: 2 }));`)
	fileChanged, err := ReadProjectFromEntry(root, filepath.Join(root, "fused/apps/a.ts"))
	// Source mutations must invalidate SourceHash so plan receipts cannot be reused across changed code.
	if err != nil || fileChanged.Envelope.SourceHash == first.Envelope.SourceHash {
		t.Fatalf("source file change must alter SourceHash: err=%v", err)
	}
}

// TestComputeProjectSourceHashMatchesCanonicalVector pins byte-for-byte parity with
// execution/src/virtual_fs.ts (computeSourceSetDigest) and Engine's ComputeCanonicalProjectSourceHash.
// The vector includes U+FB00 (ﬀ) and U+1F680 (🚀) because UTF-8 byte order places ﬀ before 🚀
// (opposite of UTF-16 code unit order) and multi-byte characters distinguish byte length from rune/UTF-16 length.
func TestComputeProjectSourceHashMatchesCanonicalVector(t *testing.T) {
	// Verified directly against execution/dist/src/virtual_fs.js computeSourceSetDigest.
	const wantDigest = "sha256:4c8f9123e8c24a5633de73225ef771515186a8b62ecba5038a42d91b8c86d972"
	// Supply files out of order to confirm UTF-8 byte sorting is enforced internally.
	files := []ProjectSourceFile{
		{Path: "fused/lib/🚀.ts", Content: "export const rocket = \"🚀 世界\";\n"},
		{Path: "fused/lib/ﬀ.ts", Content: "export const lig = \"café\";\n"},
		{Path: "fused/apps/a.ts", Content: "import { greeting } from \"../lib/café\";\nexport default app(\"a\", { version: \"1.0.0\" }, () => greeting);\n"},
		{Path: "fused/lib/café.ts", Content: "export const greeting = \"héllo 世界 🚀\";\n"},
	}
	got := ComputeProjectSourceHash(ProjectEnvelopeVersion, "fused/apps/a.ts", "sha256:ignored-lock", files)
	if got != wantDigest {
		t.Fatalf("ComputeProjectSourceHash() = %q, want %q", got, wantDigest)
	}
	// Sibling envelope metadata must not alter the canonical source-set digest.
	gotOtherMeta := ComputeProjectSourceHash(99, "other.ts", "sha256:different", files)
	if gotOtherMeta != wantDigest {
		t.Fatalf("sibling envelope metadata altered canonical digest: got %q, want %q", gotOtherMeta, wantDigest)
	}
}

// TestLegacyV1UnifiedAppYAMLAndBundleDigestRejected preserves migrated non-v1 guardrails.
func TestLegacyV1UnifiedAppYAMLAndBundleDigestRejected(t *testing.T) {
	root := t.TempDir()
	legacyYAML := "apiVersion: fused/v1\nkind: unified_app\nname: legacy\nversion: 1.0.0\nbucket: default\nsource: 'export default app(\"legacy\", { version: \"1.0.0\" });'\n"
	path := writeProjectFile(t, root, ".fused/unified_app/legacy.yaml", legacyYAML)
	if _, err := ParseFile(path); err == nil || !strings.Contains(err.Error(), "fused/apps/") {
		t.Fatalf("expected v2 migration error for legacy YAML, got %v", err)
	}

	digest := "sha256:" + strings.Repeat("a", 64)
	for _, tc := range []struct {
		name           string
		source, digest string
		wantErr        bool
	}{
		{name: "digest without source", digest: digest, wantErr: true},
		{name: "digest with source", source: "export default {};", digest: digest, wantErr: true},
		{name: "empty source", wantErr: true},
		{name: "inline source only", source: "export default {};"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &AppConfig{Name: "app", Version: "1.0.0", Bucket: "default", Source: tc.source, BundleDigest: tc.digest, Services: map[string]AppService{"crm": {Version: "v1", Operations: []string{"list"}}}}
			err := validateUnifiedAppKindFields(cfg)
			if (err != nil) != tc.wantErr {
				t.Fatalf("validateUnifiedAppKindFields() error = %v, wantErr = %t", err, tc.wantErr)
			}
		})
	}
}

// TestExtractProjectDeclarationsFindsSourcesAndRefs verifies static extraction for sync without JS execution.
func TestExtractProjectDeclarationsFindsSourcesAndRefs(t *testing.T) {
	files := []ProjectSourceFile{
		{
			Path: "fused/apps/billing.ts",
			Content: `
import { app, useService, useApp } from "@fused/unified-app";
import { defineServiceSource } from "@fused/services";
const custom = defineServiceSource("acme", {
  from: { kind: "openapi", location: "./specs/acme.json" },
  headers: { "X-Api-Version": "2026-01" },
  auth: { type: "bearer", name: "acme_bearer" },
});
const crm = useService("crm", { version: "2.1.0" });
const ledger = useApp("ledger", { version: "1.2.0", team: "finance" });
export default app("billing", { version: "1.0.0" }, () => ({ custom, crm, ledger }));
`,
		},
	}
	sources, svcRefs, appRefs := ExtractProjectDeclarations(files)
	if len(sources) != 1 || sources[0].Name != "acme" || sources[0].FromKind != "openapi" || sources[0].Location != "./specs/acme.json" || sources[0].Headers["X-Api-Version"] != "2026-01" || !sources[0].HasAuth {
		t.Fatalf("unexpected sources: %#v", sources)
	}
	if len(svcRefs) != 1 || svcRefs[0].Ref != "crm" || svcRefs[0].Version != "2.1.0" {
		t.Fatalf("unexpected service refs: %#v", svcRefs)
	}
	if len(appRefs) != 1 || appRefs[0].Name != "ledger" || appRefs[0].Version != "1.2.0" || appRefs[0].Team != "finance" {
		t.Fatalf("unexpected app refs: %#v", appRefs)
	}
}

// TestValidatedRelPathWithinRoot verifies strict containment, separator, traversal, and symlink checks.
func TestValidatedRelPathWithinRoot(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside.ts")
	if err := os.WriteFile(outside, []byte("export const x = 1;"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeProjectFile(t, root, "sub/ok.ts", "export const ok = true;")
	if err := os.Symlink(outside, filepath.Join(root, "link.ts")); err != nil {
		t.Fatalf("create leaf symlink: %v", err)
	}
	if err := os.Symlink(filepath.Dir(outside), filepath.Join(root, "linked-dir")); err != nil {
		t.Fatalf("create ancestor symlink: %v", err)
	}
	if err := os.Symlink(filepath.Join(root, "missing-target"), filepath.Join(root, "dangling.ts")); err != nil {
		t.Fatalf("create dangling symlink: %v", err)
	}

	// Reject every unsafe relative path spelling and symlink ancestor/leaf.
	bad := []string{
		"",
		"   ",
		".",
		"..",
		"../outside.ts",
		"../../apps/billing.ts",
		"sub/../ok.ts",
		"/abs/path",
		`C:\Windows\System32`,
		`sub\ok.ts`,
		"bad\x00name.ts",
		"bad\xffname.ts",
		"link.ts",
		"linked-dir/outside.ts",
		"dangling.ts",
		"sub/ok.ts/child.ts",
	}
	for _, rel := range bad {
		if got, err := ValidatedRelPathWithinRoot(root, rel); err == nil {
			t.Errorf("ValidatedRelPathWithinRoot(%q) = %q, want error", rel, got)
		}
	}

	// Existing regular files and not-yet-created destination paths beneath non-symlink ancestors succeed.
	for _, tc := range []struct{ in, want string }{
		{"sub/ok.ts", "sub/ok.ts"},
		{"./sub/ok.ts", "sub/ok.ts"},
		{"sub/new/child.d.ts", "sub/new/child.d.ts"},
	} {
		got, err := ValidatedRelPathWithinRoot(root, tc.in)
		if err != nil || got != tc.want {
			t.Errorf("ValidatedRelPathWithinRoot(%q) = (%q, %v), want (%q, nil)", tc.in, got, err, tc.want)
		}
	}
}

// TestProjectReaderImportScannerHardening covers template interpolations, regex literals, and ASI export boundaries.
func TestProjectReaderImportScannerHardening(t *testing.T) {
	cases := []struct {
		name    string
		source  string
		wantErr string
	}{
		{
			name:    "dynamic import inside template interpolation",
			source:  "import { app } from \"@fused/unified-app\";\nconst s = `${import(\"./evil\")}`;\nexport default app(\"a\", { version: \"1.0.0\" }, () => s);",
			wantErr: "dynamic import()",
		},
		{
			name:    "require inside nested template interpolation",
			source:  "import { app } from \"@fused/unified-app\";\nconst s = `${`inner ${require(\"fs\")}`}`;\nexport default app(\"a\", { version: \"1.0.0\" }, () => s);",
			wantErr: "require()",
		},
		{
			name:    "disallowed import after regex literal with single quote",
			source:  "const re = /'unclosed/;\nimport \"lodash\";\nexport default app(\"a\", { version: \"1.0.0\" }, () => re);",
			wantErr: "disallowed external import",
		},
		{
			name:    "disallowed import after regex literal char class",
			source:  "const re = /['\"/]/;\nimport \"lodash\";\nexport default app(\"a\", { version: \"1.0.0\" }, () => re);",
			wantErr: "disallowed external import",
		},
		{
			name:    "disallowed import after ASI export const",
			source:  "export const x = 1\nimport \"lodash\"\nexport default app(\"a\", { version: \"1.0.0\" }, () => x);",
			wantErr: "disallowed external import",
		},
		{
			name:    "disallowed import after ASI local export block",
			source:  "const a = 1;\nexport { a }\nimport \"lodash\"\nexport default app(\"a\", { version: \"1.0.0\" }, () => a);",
			wantErr: "disallowed external import",
		},
		{
			name:    "disallowed re-export type from",
			source:  "export type { Foo } from \"lodash\";\nexport default app(\"a\", { version: \"1.0.0\" }, () => ({}));",
			wantErr: "disallowed external import",
		},
		{
			name:    "disallowed re-export namespace from",
			source:  "export * as lodash from \"lodash\";\nexport default app(\"a\", { version: \"1.0.0\" }, () => ({}));",
			wantErr: "disallowed external import",
		},
		{
			name:    "regex literal containing import( does not false positive",
			source:  "import { app } from \"@fused/unified-app\";\nconst re = /import\\(/;\nexport default app(\"a\", { version: \"1.0.0\" }, () => re);",
			wantErr: "",
		},
		{
			name:    "division operators do not mask following import",
			source:  "const a = 10 / 2; const b = 20 / 4;\nimport \"lodash\";\nexport default app(\"a\", { version: \"1.0.0\" }, () => a + b);",
			wantErr: "disallowed external import",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeProjectFile(t, root, "fused/apps/a.ts", tc.source)
			_, err := ReadProjectFromEntry(root, filepath.Join(root, "fused/apps/a.ts"))
			// Assert exact error presence and substring matching the bypass vector under test.
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

// TestProjectReaderRejectsSymlinkFusedDirAndLock verifies symlinked fused/ roots and lockfiles fail closed.
func TestProjectReaderRejectsSymlinkFusedDirAndLock(t *testing.T) {
	// Case 1: symlinked fused/ directory must be rejected by DiscoverProjectEntries.
	root := t.TempDir()
	realFused := filepath.Join(t.TempDir(), "fused")
	writeProjectFile(t, realFused, "apps/a.ts", `import { app } from "@fused/unified-app"; export default app("a", { version: "1.0.0" }, () => ({}));`)
	if err := os.Symlink(realFused, filepath.Join(root, "fused")); err != nil {
		t.Fatalf("create fused symlink: %v", err)
	}
	if _, err := DiscoverProjectEntries(root); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected symlink rejection for fused/, got %v", err)
	}

	// Case 2: symlinked contracts.lock.json must be rejected by readContractsLockDigest.
	root2 := t.TempDir()
	outsideLock := filepath.Join(t.TempDir(), "lock.json")
	if err := os.WriteFile(outsideLock, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root2, "fused"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideLock, filepath.Join(root2, "fused/contracts.lock.json")); err != nil {
		t.Fatalf("create lock symlink: %v", err)
	}
	if _, err := readContractsLockDigest(root2); err == nil || !strings.Contains(err.Error(), "regular non-symlink") {
		t.Fatalf("expected symlink rejection for lockfile, got %v", err)
	}
}

// TestProjectConfigKeyPreservesSemVerBuildMetadata ensures '+' in SemVer build metadata matches Engine config_key
// while unsafe path characters in name or version remain sanitized.
func TestProjectConfigKeyPreservesSemVerBuildMetadata(t *testing.T) {
	gotApp := projectConfigKey(ProjectEntryMeta{Kind: ProjectRootApp, Name: "billing", Version: "1.0.0+build.1"}, "fused/apps/billing.ts")
	if gotApp != "unified_app:billing:1.0.0+build.1" {
		t.Fatalf("app config_key = %q, want %q", gotApp, "unified_app:billing:1.0.0+build.1")
	}
	gotSvc := projectConfigKey(ProjectEntryMeta{Kind: ProjectRootService, Name: "crm", Version: "2.0.0+meta/1"}, "fused/services/crm.ts")
	if gotSvc != "service:crm:2.0.0+meta-1" {
		t.Fatalf("service config_key = %q, want %q", gotSvc, "service:crm:2.0.0+meta-1")
	}
}

// TestServiceSourceProtocolsAndShorthandExtraction verifies all 5 documented protocols in both { kind, location }
// and ergonomic { <protocol>: "<location>" } shorthand forms alongside auth, security, and static headers.
func TestServiceSourceProtocolsAndShorthandExtraction(t *testing.T) {
	files := []ProjectSourceFile{
		{
			Path: "fused/services/catalog.ts",
			Content: `
import { service, defineServiceSource as defSrc } from "@fused/services";

export const s1 = defSrc("01-openapi-explicit", {
  from: { kind: "openapi", location: "./specs/openapi.yaml" },
  headers: { "X-Api-Version": "2026-01" },
  auth: { bearer: { scheme: "bearer" } },
  security: [["bearer"]],
});
export const s2 = defSrc("02-openapi-short", {
  from: { openapi: "./specs/openapi-short.yaml" },
} as const);
export const s3 = defSrc("03-mcp-explicit", {
  from: { kind: "mcp", location: "https://mcp.example.com/v1" },
  auth: { bearer: true },
});
export const s4 = defSrc("04-mcp-short", {
  from: { mcp: "https://mcp.example.com/short" },
});
export const s5 = defSrc("05-a2a-explicit", {
  from: { kind: "a2a", location: "https://a2a.example.com/agent.json" },
});
export const s6 = defSrc("06-a2a-short", {
  from: { a2a: "https://a2a.example.com/short.json" },
});
export const s7 = defSrc("07-gdisc-explicit", {
  from: { kind: "googleDiscovery", location: "./specs/discovery.json" },
});
export const s8 = defSrc("08-gdisc-short", {
  from: { googleDiscovery: "https://discovery.example.com/v1" },
});
export const s9 = defSrc("09-graphql-explicit", {
  from: { kind: "graphql", location: "./specs/schema.graphql" },
  auth: { apiKey: { in: "header", paramName: "X-Graph-Key" } },
});
export const s10 = defSrc("10-graphql-short", {
  from: { graphql: "https://api.example.com/graphql" },
});

export default service("catalog", { version: "1.0.0" }, () => ({}));
`,
		},
	}

	sources, _, _, err := ExtractAndValidateProjectDeclarations(files)
	// Valid protocol forms across both explicit and shorthand shapes must extract without errors.
	if err != nil {
		t.Fatalf("ExtractAndValidateProjectDeclarations() unexpected error: %v", err)
	}
	want := []struct {
		name        string
		kind        string
		loc         string
		hasAuth     bool
		hasSecurity bool
		hasHeaders  bool
	}{
		{"01-openapi-explicit", "openapi", "./specs/openapi.yaml", true, true, true},
		{"02-openapi-short", "openapi", "./specs/openapi-short.yaml", false, false, false},
		{"03-mcp-explicit", "mcp", "https://mcp.example.com/v1", true, false, false},
		{"04-mcp-short", "mcp", "https://mcp.example.com/short", false, false, false},
		{"05-a2a-explicit", "a2a", "https://a2a.example.com/agent.json", false, false, false},
		{"06-a2a-short", "a2a", "https://a2a.example.com/short.json", false, false, false},
		{"07-gdisc-explicit", "googleDiscovery", "./specs/discovery.json", false, false, false},
		{"08-gdisc-short", "googleDiscovery", "https://discovery.example.com/v1", false, false, false},
		{"09-graphql-explicit", "graphql", "./specs/schema.graphql", true, false, false},
		{"10-graphql-short", "graphql", "https://api.example.com/graphql", false, false, false},
	}
	// Ensure every declared source was discovered in deterministic sorted order.
	if len(sources) != len(want) {
		t.Fatalf("got %d sources, want %d: %#v", len(sources), len(want), sources)
	}
	for idx, tc := range want {
		got := sources[idx]
		// Verify normalized protocol kind, location, and optional auth/security/header presence flags.
		if got.Name != tc.name || got.FromKind != tc.kind || got.Location != tc.loc ||
			got.HasAuth != tc.hasAuth || got.HasSecurity != tc.hasSecurity || got.HasHeaders != tc.hasHeaders {
			t.Fatalf("sources[%d] = %#v, want %+v", idx, got, tc)
		}
	}
	// Confirm explicit security tuple raw text was preserved on the first declaration.
	if sources[0].RawSecuritySpec != `[["bearer"]]` {
		t.Fatalf("RawSecuritySpec = %q, want [[\"bearer\"]]", sources[0].RawSecuritySpec)
	}
}

// TestServiceSourceRejectsTemplatedHeadersAndDynamicExpressions ensures static extraction fails closed
// on ${bucket.*}/${resource.*} header templates, smuggling/secret headers, dynamic expressions, and bad protocols.
func TestServiceSourceRejectsTemplatedHeadersAndDynamicExpressions(t *testing.T) {
	cases := []struct {
		name    string
		snippet string
		wantErr string
	}{
		{
			name:    "bucket values template header",
			snippet: `defineServiceSource("acme", { from: { openapi: "./a.yaml" }, headers: { "X-Tenant": "${bucket.values.tenant}" } });`,
			wantErr: "dynamic templates are only supported on useService()",
		},
		{
			name:    "bucket secrets template header",
			snippet: `defineServiceSource("acme", { from: { openapi: "./a.yaml" }, headers: { "X-Custom": "${bucket.secrets.key}" } });`,
			wantErr: "dynamic templates are only supported on useService()",
		},
		{
			name:    "resource template header",
			snippet: `defineServiceSource("acme", { from: { mcp: "https://mcp.example" }, headers: { "X-Region": "${resource.region}" } });`,
			wantErr: "dynamic templates are only supported on useService()",
		},
		{
			name:    "protected authorization header",
			snippet: `defineServiceSource("acme", { from: { openapi: "./a.yaml" }, headers: { "Authorization": "custom" } });`,
			wantErr: "protected or auth-smuggling header",
		},
		{
			name:    "smuggling x-api-key header",
			snippet: `defineServiceSource("acme", { from: { openapi: "./a.yaml" }, headers: { "X-Api-Key": "custom" } });`,
			wantErr: "protected or auth-smuggling header",
		},
		{
			name:    "inline secret literal header",
			snippet: `defineServiceSource("acme", { from: { openapi: "./a.yaml" }, headers: { "X-Vendor": "sk_live_1234567890abcdef" } });`,
			wantErr: "inline secret literal",
		},
		{
			name:    "dynamic source name variable",
			snippet: `const svcName = "acme"; defineServiceSource(svcName, { from: { openapi: "./a.yaml" } });`,
			wantErr: "static string literal",
		},
		{
			name:    "dynamic options variable",
			snippet: `const opts = { from: { openapi: "./a.yaml" } }; defineServiceSource("acme", opts);`,
			wantErr: "static object literal",
		},
		{
			name:    "dynamic from location expression",
			snippet: `defineServiceSource("acme", { from: { openapi: process.env.SPEC_URL } });`,
			wantErr: "dynamic or unsupported identifier",
		},
		{
			name:    "template interpolation in header",
			snippet: "const env = 'prod'; defineServiceSource('acme', { from: { openapi: './a.yaml' }, headers: { 'X-Env': `${env}` } });",
			wantErr: "template literal interpolation",
		},
		{
			name:    "dynamic auth call expression",
			snippet: `defineServiceSource("acme", { from: { openapi: "./a.yaml" }, auth: getAuth() });`,
			wantErr: "dynamic or unsupported identifier",
		},
		{
			name:    "dynamic security identifier",
			snippet: `defineServiceSource("acme", { from: { openapi: "./a.yaml" }, auth: { bearer: true }, security: secMatrix });`,
			wantErr: "dynamic or unsupported identifier",
		},
		{
			name:    "security without auth",
			snippet: `defineServiceSource("acme", { from: { openapi: "./a.yaml" }, security: [["bearer"]] });`,
			wantErr: "security requires an auth declaration",
		},
		{
			name:    "unsupported protocol shorthand",
			snippet: `defineServiceSource("acme", { from: { grpc: "./service.proto" } });`,
			wantErr: "supported protocol shorthand keys",
		},
		{
			name:    "unsupported explicit protocol kind",
			snippet: `defineServiceSource("acme", { from: { kind: "grpc", location: "./service.proto" } });`,
			wantErr: "unsupported defineServiceSource protocol",
		},
		{
			// Two endpoint contracts cannot share one version, so multi-surface from stays ambiguous here.
			name:    "ambiguous multiple endpoint contracts",
			snippet: `defineServiceSource("acme", { from: { openapi: "./a.yaml", graphql: "./schema.graphql" } });`,
			wantErr: "exactly one endpoint contract",
		},
		{
			// Attachments with no endpoint contract have no version to land on.
			name:    "attachments without endpoint contract",
			snippet: `defineServiceSource("acme", { from: { a2a: "./agent.json", mcp: "https://mcp.example" } });`,
			wantErr: "exactly one endpoint contract",
		},
		{
			name:    "blank attachment location",
			snippet: `defineServiceSource("acme", { from: { openapi: "./a.yaml", a2a: "" } });`,
			wantErr: "from.a2a must be a non-empty string",
		},
		{
			name:    "conflicting attachment under same name",
			snippet: `defineServiceSource("acme", { from: { openapi: "./a.yaml", a2a: "./x.json" } }); defineServiceSource("acme", { from: { openapi: "./a.yaml", a2a: "./y.json" } });`,
			wantErr: "conflicting defineServiceSource definition",
		},
		{
			name:    "conflicting duplicate service source definitions",
			snippet: `defineServiceSource("acme", { from: { openapi: "./a.yaml" } }); defineServiceSource("acme", { from: { openapi: "./b.yaml" } });`,
			wantErr: "conflicting defineServiceSource definition",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			files := []ProjectSourceFile{{
				Path:    "fused/services/bad.ts",
				Content: "import { defineServiceSource, service } from \"@fused/services\";\n" + tc.snippet + "\nexport default service(\"bad\", { version: \"1.0.0\" }, () => ({}));\n",
			}}
			_, _, _, err := ExtractAndValidateProjectDeclarations(files)
			// Every invalid or dynamic declaration must fail closed with the expected reason substring.
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

// TestServiceSourceExtractsMultiSurfaceAttachments verifies multi-surface `from` yields one primary endpoint
// contract plus kind-sorted a2a/mcp attachments, and that key order alone never creates a conflict.
func TestServiceSourceExtractsMultiSurfaceAttachments(t *testing.T) {
	files := []ProjectSourceFile{{
		Path: "fused/services/billing.ts",
		Content: `import { defineServiceSource } from "@fused/services";
defineServiceSource("acme-billing", { from: { openapi: "../specs/billing.yaml", mcp: "https://mcp.acme.example", a2a: "../specs/agent.json" } });
defineServiceSource("acme-billing", { from: { a2a: "../specs/agent.json", openapi: "../specs/billing.yaml", mcp: "https://mcp.acme.example" } });
`,
	}}
	sources, _, _, err := ExtractAndValidateProjectDeclarations(files)
	if err != nil {
		t.Fatalf("ExtractAndValidateProjectDeclarations: %v", err)
	}
	// Reordered duplicate declarations deduplicate into a single source.
	if len(sources) != 1 {
		t.Fatalf("got %d sources, want 1: %+v", len(sources), sources)
	}
	want := []ServiceSourceSurface{{Kind: "a2a", Location: "../specs/agent.json"}, {Kind: "mcp", Location: "https://mcp.acme.example"}}
	if sources[0].FromKind != "openapi" || sources[0].Location != "../specs/billing.yaml" || !reflect.DeepEqual(sources[0].Attach, want) {
		t.Fatalf("unexpected multi-surface declaration: %+v", sources[0])
	}
	// Directly constructed declarations with an attachable primary are rejected by validation.
	bad := ProjectServiceSourceDecl{Name: "x", FromKind: "a2a", Location: "./a.json", Attach: []ServiceSourceSurface{{Kind: "mcp", Location: "https://m"}}}
	if err := ValidateServiceSourceDecl(bad); err == nil || !strings.Contains(err.Error(), "exactly one endpoint contract") {
		t.Fatalf("ValidateServiceSourceDecl(a2a primary with attachment) err = %v", err)
	}
}

// TestServiceSourceConflictFingerprintsAndQuotedLiteralHardening verifies cross-directory location normalization,
// auth/security/headers conflict detection, shared JS escape decoding, and unterminated escaped-quote / template detection.
func TestServiceSourceConflictFingerprintsAndQuotedLiteralHardening(t *testing.T) {
	// 1. Cross-directory declarations resolving to the SAME project-relative spec with semantically identical auth/headers deduplicate.
	sameTargetFiles := []ProjectSourceFile{
		{
			Path: "fused/apps/billing.ts",
			Content: `import { defineServiceSource } from "@fused/services";
defineServiceSource("acme", {
  from: { openapi: "../specs/acme.yaml" },
  headers: { "X-Env": "prod", "X-Region": "eu" },
  auth: { bearer: { scheme: "bearer" } },
  security: [["bearer"]],
});`,
		},
		{
			Path: "fused/apps/sub/nested.ts",
			Content: `import { defineServiceSource } from "@fused/services";
defineServiceSource("acme", {
  from: { kind: "openapi", location: "../../specs/acme.yaml" },
  headers: { "X-Region": 'eu', "X-Env": 'prod' },
  auth: { bearer: { scheme: 'bearer' } },
  security: [['bearer']],
});`,
		},
	}
	deduped, _, _, err := ExtractAndValidateProjectDeclarations(sameTargetFiles)
	// Semantically identical definitions resolving to fused/specs/acme.yaml must deduplicate cleanly to 1 entry.
	if err != nil || len(deduped) != 1 {
		t.Fatalf("expected clean cross-directory deduplication, got len=%d err=%v", len(deduped), err)
	}

	// 2. Differing resolved relative locations, headers, auth, or security under the same source name must conflict.
	conflictCases := []struct {
		name  string
		fileA ProjectSourceFile
		fileB ProjectSourceFile
	}{
		{
			name:  "same raw ./spec.yaml in different directories resolves to different files",
			fileA: ProjectSourceFile{Path: "fused/apps/a.ts", Content: `defineServiceSource("acme", { from: { openapi: "./spec.yaml" } });`},
			fileB: ProjectSourceFile{Path: "fused/services/b.ts", Content: `defineServiceSource("acme", { from: { openapi: "./spec.yaml" } });`},
		},
		{
			name:  "differing static headers",
			fileA: ProjectSourceFile{Path: "fused/apps/a.ts", Content: `defineServiceSource("acme", { from: { mcp: "https://mcp.example" }, headers: { "X-Env": "prod" } });`},
			fileB: ProjectSourceFile{Path: "fused/services/b.ts", Content: `defineServiceSource("acme", { from: { mcp: "https://mcp.example" }, headers: { "X-Env": "staging" } });`},
		},
		{
			name:  "differing auth schemes",
			fileA: ProjectSourceFile{Path: "fused/apps/a.ts", Content: `defineServiceSource("acme", { from: { mcp: "https://mcp.example" }, auth: { bearer: true } });`},
			fileB: ProjectSourceFile{Path: "fused/services/b.ts", Content: `defineServiceSource("acme", { from: { mcp: "https://mcp.example" }, auth: { mtls: true } });`},
		},
		{
			name:  "differing security tuples",
			fileA: ProjectSourceFile{Path: "fused/apps/a.ts", Content: `defineServiceSource("acme", { from: { mcp: "https://mcp.example" }, auth: { bearer: true, mtls: true }, security: [["bearer"]] });`},
			fileB: ProjectSourceFile{Path: "fused/services/b.ts", Content: `defineServiceSource("acme", { from: { mcp: "https://mcp.example" }, auth: { bearer: true, mtls: true }, security: [["mtls"]] });`},
		},
	}
	for _, tc := range conflictCases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, _, err := ExtractAndValidateProjectDeclarations([]ProjectSourceFile{tc.fileA, tc.fileB})
			// Conflicting duplicate definitions must fail closed rather than silently dropping one declaration.
			if err == nil || !strings.Contains(err.Error(), "conflicting defineServiceSource definition") {
				t.Fatalf("expected conflict error, got %v", err)
			}
		})
	}

	// 3. Shared readStringLiteral decodes standard JS/TS escapes (\uHHHH, \xHH, \n, \") accurately.
	decoded, nextPos, ok := readStringLiteral([]byte(`"A\x42\u0043\n\"ok\""`), 0)
	if !ok || decoded != "ABC\n\"ok\"" || nextPos != len(`"A\x42\u0043\n\"ok\""`) {
		t.Fatalf("readStringLiteral() = (%q, %d, %v), want (\"ABC\\n\\\"ok\\\"\", %d, true)", decoded, nextPos, ok, len(`"A\x42\u0043\n\"ok\""`))
	}

	// 4. Escaped trailing quotes and unclosed template `${...}` interpolations must be flagged as unterminated.
	for _, unclosed := range []string{
		`"unterminated\"`,
		"'unterminated\\'",
		"`unterminated ${foo",
		"`nested ${\"unclosed}`",
	} {
		if _, closed := skipQuotedLiteralClosed([]byte(unclosed), 0); closed {
			t.Errorf("skipQuotedLiteralClosed(%q) reported closed=true, want false", unclosed)
		}
		if _, err := splitStaticCallArgs(unclosed); err == nil {
			t.Errorf("splitStaticCallArgs(%q) succeeded, want unterminated error", unclosed)
		}
	}
}

// TestParseFileAndLoadRunPublishedServiceAndAppOrdering verifies explicit -f parsing, helper skipping,
// zero collision with .fused/services/*.yaml (type: services), and KindWorkspace -> KindPublishedService -> KindUnifiedApp ordering.
func TestParseFileAndLoadRunPublishedServiceAndAppOrdering(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)

	writeProjectFile(t, root, ".fused/services/allowlist.yaml", `apiVersion: fused/v1
type: services
services:
  jira:
    versions:
      - version: "3.0.0"
`)
	jiraPath := writeProjectFile(t, root, "fused/services/jira.ts", `import { cache, retry, service, useService } from "@fused/services";
export function useJira() {
  const jira = useService("@atlassian/jira@3", { headers: { "X-Atlassian-Token": "no-check" } });
  jira.getIssue.use(cache("5m", { clearedBy: [jira.editIssue] }), retry(5));
  return jira;
}
export default service("@acme/jira", { team: "platform", version: "1.0.0" }, () => useJira());
`)
	helperSvcPath := writeProjectFile(t, root, "fused/services/internal-billing.ts", `import { cache, useService } from "@fused/services";
export function useBilling() {
  const billing = useService("@acme/billing@1");
  billing.getInvoice.use(cache("2m"));
  return billing;
}
`)
	appPath := writeProjectFile(t, root, "fused/apps/support.ts", `import { app } from "@fused/unified-app";
import { useJira } from "../services/jira";
export default app("support", { team: "support", version: "2.0.0" }, () => {
  const jira = useJira();
  return { getIssue: jira.getIssue };
});
`)
	writeProjectFile(t, root, "fused/apps/shared-helper.ts", `export const helperOnly = true;
`)

	// 1. Explicit ParseFile on fused/services/jira.ts produces KindPublishedService with v2 envelope and service:* key.
	parsedSvc, err := ParseFile(jiraPath)
	// Explicit service entry parsing must succeed without treating the file as a Unified App.
	if err != nil {
		t.Fatalf("ParseFile(jira.ts) unexpected error: %v", err)
	}
	// Verify KindPublishedService, envelope hashes, and extracted team/version metadata.
	if parsedSvc.Kind != KindPublishedService || parsedSvc.Project == nil || parsedSvc.ProjectMeta == nil {
		t.Fatalf("unexpected parsed service config: %#v", parsedSvc)
	}
	// Confirm service config_key, source_hash, and static identity hints match Engine expectations.
	if parsedSvc.ConfigKey != "service:-acme-jira:1.0.0" || parsedSvc.SourceHash != parsedSvc.Project.SourceHash ||
		parsedSvc.ProjectMeta.Kind != ProjectRootService || parsedSvc.ProjectMeta.Name != "@acme/jira" ||
		parsedSvc.ProjectMeta.Team != "platform" || parsedSvc.ProjectMeta.Version != "1.0.0" {
		t.Fatalf("unexpected service identity/hash: key=%q hash=%q meta=%#v", parsedSvc.ConfigKey, parsedSvc.SourceHash, parsedSvc.ProjectMeta)
	}

	// 2. Explicit ParseFile on fused/apps/support.ts produces KindUnifiedApp and bundles reachable ../services/jira.ts.
	parsedApp, err := ParseFile(appPath)
	// Explicit app entry parsing must continue producing KindUnifiedApp.
	if err != nil || parsedApp.Kind != KindUnifiedApp || parsedApp.ConfigKey != "unified_app:support:2.0.0" {
		t.Fatalf("ParseFile(support.ts) = (%#v, %v), want KindUnifiedApp", parsedApp, err)
	}

	// 3. Explicit ParseFile on a helper module without default export fails closed.
	if _, err := ParseFile(helperSvcPath); err == nil || !strings.Contains(err.Error(), "helper modules cannot be deployed standalone") {
		t.Fatalf("expected standalone helper rejection, got %v", err)
	}

	// 4. Workspace-wide LoadRun("") skips helper modules, normalizes .fused/services/*.yaml to KindWorkspace,
	// and orders KindWorkspace -> KindPublishedService -> KindUnifiedApp.
	run, err := LoadRun("")
	// Mixed workspace discovery must succeed cleanly.
	if err != nil {
		t.Fatalf("LoadRun(\"\") unexpected error: %v", err)
	}
	// Expect exactly 3 deployable configs (workspace allowlist, published service, and unified app).
	if len(run.Configs) != 3 {
		t.Fatalf("got %d configs, want 3: %#v", len(run.Configs), run.Configs)
	}
	// Enforce deterministic phase ordering so workspace allowlists and shared services precede consumer apps.
	if run.Configs[0].Kind != KindWorkspace || run.Configs[1].Kind != KindPublishedService || run.Configs[2].Kind != KindUnifiedApp {
		t.Fatalf("unexpected config order: [%s, %s, %s]", run.Configs[0].Kind, run.Configs[1].Kind, run.Configs[2].Kind)
	}
	// Confirm discovered service entry retains its canonical path, config_key, and envelope digest.
	if run.Configs[1].Path != "fused/services/jira.ts" || run.Configs[1].ConfigKey != "service:-acme-jira:1.0.0" || run.Configs[1].Project == nil {
		t.Fatalf("unexpected discovered service config: %#v", run.Configs[1])
	}
	// Confirm discovered app entry retains its canonical path and config_key.
	if run.Configs[2].Path != "fused/apps/support.ts" || run.Configs[2].ConfigKey != "unified_app:support:2.0.0" {
		t.Fatalf("unexpected discovered app config: %#v", run.Configs[2])
	}
}

// TestPublishedServiceRejectsMisplacedRootsDuplicateIdentitiesAndYAML verifies fail-closed guards for service(...) roots.
func TestPublishedServiceRejectsMisplacedRootsDuplicateIdentitiesAndYAML(t *testing.T) {
	// 1. YAML kind: published_service is rejected with guidance toward fused/services/<name>.ts.
	if _, err := Parse([]byte("apiVersion: fused/v1\nkind: published_service\nname: bad\n"), "bad.yaml"); err == nil || !strings.Contains(err.Error(), "fused/services/") {
		t.Fatalf("expected published_service YAML rejection, got %v", err)
	}

	// 2. Misplaced export default app(...) inside fused/services/ fails on explicit ParseFile as well as discovery.
	misplacedRoot := t.TempDir()
	misplacedPath := writeProjectFile(t, misplacedRoot, "fused/services/wrong.ts", `import { app } from "@fused/unified-app";
export default app("wrong", { version: "1.0.0" }, () => ({}));
`)
	// Explicit -f parsing must enforce canonical directory root kinds identically to directory discovery.
	if _, err := ParseFile(misplacedPath); err == nil || !strings.Contains(err.Error(), "expected service(...)") {
		t.Fatalf("expected misplaced app(...) in fused/services/ rejection, got %v", err)
	}

	// 3. Duplicate service(...) identities across two files in fused/services/ fail LoadRun("").
	dupRoot := t.TempDir()
	t.Chdir(dupRoot)
	writeProjectFile(t, dupRoot, "fused/services/jira_a.ts", `import { service } from "@fused/services";
export default service("@acme/jira", { version: "1.0.0" }, () => ({}));
`)
	writeProjectFile(t, dupRoot, "fused/services/jira_b.ts", `import { service } from "@fused/services";
export default service("@acme/jira", { version: "1.0.0" }, () => ({}));
`)
	// Duplicate immutable (service_ref, version) config keys cannot coexist in one desired-state run.
	if _, err := LoadRun(""); err == nil || !strings.Contains(err.Error(), "duplicate config identity") {
		t.Fatalf("expected duplicate service identity rejection, got %v", err)
	}
}

// TestExtractProjectDeclarationsSplitsInlineVersionSelectors verifies "@scope/name@major" and "app@major" extraction.
func TestExtractProjectDeclarationsSplitsInlineVersionSelectors(t *testing.T) {
	files := []ProjectSourceFile{{
		Path: "fused/apps/support.ts",
		Content: `import { useService } from "@fused/services";
import { app, useApp } from "@fused/unified-app";
export default app("support", { version: "2.0.0" }, () => {
  const jira = useService("@atlassian/jira@3");
  const unversioned = useService("@acme/billing");
  const directory = useApp("employee-directory@1", { team: "platform" });
  return { jira, unversioned, directory };
});
`,
	}}
	_, svcRefs, appRefs := ExtractProjectDeclarations(files)
	// Expect both scoped @acme/billing (unversioned) and @atlassian/jira (version "3").
	if len(svcRefs) != 2 ||
		svcRefs[0].Ref != "@acme/billing" || svcRefs[0].Version != "" ||
		svcRefs[1].Ref != "@atlassian/jira" || svcRefs[1].Version != "3" {
		t.Fatalf("unexpected extracted service refs: %#v", svcRefs)
	}
	// Expect employee-directory split into Name="employee-directory", Version="1", Team="platform".
	if len(appRefs) != 1 || appRefs[0].Name != "employee-directory" || appRefs[0].Version != "1" || appRefs[0].Team != "platform" {
		t.Fatalf("unexpected extracted app refs: %#v", appRefs)
	}
}

// TestServiceSourceHTTPURLAndUppercaseFingerprintConsistency verifies shared case-insensitive HTTP(S) URL detection
// and confirms uppercase HTTPS:// locations produce identical conflict fingerprints across directories.
func TestServiceSourceHTTPURLAndUppercaseFingerprintConsistency(t *testing.T) {
	urlCases := []struct {
		raw  string
		want bool
	}{
		{raw: "https://mcp.example.com/sse", want: true},
		{raw: "http://mcp.example.com/sse", want: true},
		{raw: "HTTPS://mcp.example.com/sse", want: true},
		{raw: "  HtTpS://agent.example.com/.well-known/agent-card.json  ", want: true},
		{raw: "HTTP://internal.example.com/spec.yaml", want: true},
		{raw: "./specs/openapi.yaml", want: false},
		{raw: "../specs/openapi.yaml", want: false},
		{raw: "ftp://example.com/spec.yaml", want: false},
		{raw: "", want: false},
	}
	for _, tc := range urlCases {
		// Verify case-insensitive scheme matching matches expected HTTP(S) classification.
		if got := IsHTTPURL(tc.raw); got != tc.want {
			t.Errorf("IsHTTPURL(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}

	// Uppercase HTTPS:// locations declared in different directories must not be joined with sourceFile directories.
	locA := normalizeServiceSourceLocationForFingerprint("fused/apps/billing.ts", "HTTPS://mcp.example.com/sse")
	locB := normalizeServiceSourceLocationForFingerprint("fused/services/nested/mcp.ts", "HTTPS://mcp.example.com/sse")
	// Both declarations refer to the exact same remote endpoint and must normalize identically.
	if locA != "HTTPS://mcp.example.com/sse" || locA != locB {
		t.Fatalf("uppercase HTTPS location normalized inconsistently across directories: locA=%q locB=%q", locA, locB)
	}

	// Duplicate defineServiceSource declarations sharing an uppercase HTTPS:// URL across directories must deduplicate cleanly.
	crossDirFiles := []ProjectSourceFile{
		{
			Path:    "fused/apps/billing.ts",
			Content: `defineServiceSource("mcp-remote", { from: { mcp: "HTTPS://mcp.example.com/sse" } });`,
		},
		{
			Path:    "fused/services/nested/mcp.ts",
			Content: `defineServiceSource("mcp-remote", { from: { kind: "mcp", location: "HTTPS://mcp.example.com/sse" } });`,
		},
	}
	sources, _, _, err := ExtractAndValidateProjectDeclarations(crossDirFiles)
	// Identical uppercase HTTPS:// service sources across directories must collapse to 1 source without conflict.
	if err != nil || len(sources) != 1 || sources[0].Location != "HTTPS://mcp.example.com/sse" {
		t.Fatalf("expected cross-directory uppercase HTTPS deduplication to 1 entry, got len=%d err=%v sources=%#v", len(sources), err, sources)
	}
}
