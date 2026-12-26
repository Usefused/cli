package configfile

import (
	"os"
	"path/filepath"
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
