/*
 * Copyright (c) 2026. TxnLab Inc.
 */

package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TxnLab/zerosignal/go/attest"
	"github.com/TxnLab/zerosignal/go/inject"

	"github.com/TxnLab/zs-proxy/internal/config"
)

// recordFixture is a release record signed by a made-up Sigstore, and one whose
// signing job skipped the approval environment. The file is zs-node's
// internal/releaserecord/releaserecordtest/record.json, which a test there
// rewrites from zerosignal's vectors.
type recordFixture struct {
	Policy     attest.ReleasePolicy `json:"policy"`
	Image      string               `json:"image"`
	Record     string               `json:"record"`
	Unapproved string               `json:"unapproved"`
}

func loadRecordFixture(t *testing.T) recordFixture {
	t.Helper()
	raw, err := os.ReadFile("testdata/release_record.json")
	if err != nil {
		t.Fatal(err)
	}
	var f recordFixture
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	return f
}

// recordedBundle is the production capture, changed to measure a node running
// image in the release compose and to serve record. Its quote's signature no
// longer verifies, so only a run without --chain can read it.
func recordedBundle(t *testing.T, image, record string) inject.TEEEvidenceBundle {
	t.Helper()
	return bundleRunning(t, releaseComposeOf(t, image), record)
}

func releaseComposeOf(t *testing.T, image string) string {
	t.Helper()
	const placeholder = "ghcr.io/txnlab/zs-node@sha256:1111111111111111111111111111111111111111111111111111111111111111"
	compose := strings.Replace(releaseCompose, placeholder, image, 1)
	if !strings.Contains(compose, image) {
		t.Fatal("the release compose no longer has the image this replaces")
	}
	return compose
}

func bundleRunning(t *testing.T, compose, record string) inject.TEEEvidenceBundle {
	t.Helper()
	b := teeCaptureBundle(t)
	var doc map[string]json.RawMessage
	if err := json.Unmarshal([]byte(b.AppCompose), &doc); err != nil {
		t.Fatal(err)
	}
	doc["docker_compose_file"] = json.RawMessage(mustJSONString(t, compose))
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	b = remeasured(t, b, func(events []map[string]any) []map[string]any {
		return setEvent(t, events, attest.EventComposeHash, hex.EncodeToString(sum[:]))
	})
	b.AppCompose, b.ReleaseRecord = string(raw), record
	return b
}

// inspectRecord runs the command against a node serving b, with the made-up
// Sigstore in place of GitHub's.
func inspectRecord(t *testing.T, tee string, policy attest.ReleasePolicy, b inject.TEEEvidenceBundle, args ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if tee != "" {
		tee = "zs:\n  tee:\n" + tee
	}
	if err := os.WriteFile(path, []byte(tee), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd, f := teeInspectCmd()
	f.releases = policy
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(append([]string{"--config", path, teeCaptureNode(t, b).URL}, args...))
	if err := cmd.Execute(); err != nil {
		t.Fatalf("tee inspect: %v\n%s", err, out.String())
	}
	return out.String()
}

func TestTeeInspect_ReleaseRecord(t *testing.T) {
	f := loadRecordFixture(t)
	good := recordedBundle(t, f.Image, f.Record)
	otherImage := "ghcr.io/txnlab/zs-node@sha256:" + strings.Repeat("7", 64)
	skeletonsOf := func(digest string) string {
		return "    trusted_compose_skeletons: [\"" + digest + "\"]\n"
	}
	const recordsOn = "    trust_release_records: true\n"
	image := "    trusted_node_images: [\"" + f.Image + "\"]\n"
	// The release's image in a compose its record doesn't name, as when an
	// operator changes only the image of the compose they already run.
	olderCompose := "# an older release\n" + releaseComposeOf(t, f.Image)
	skeleton, _, err := attest.ExtractComposeSkeleton(olderCompose)
	if err != nil {
		t.Fatal(err)
	}
	older, olderSkeleton := bundleRunning(t, olderCompose, f.Record), attest.ComposeSkeletonDigest(skeleton)

	const refused = "[NOT on zs.tee.trusted_node_images]"
	for _, tc := range []struct {
		name   string
		tee    string
		bundle inject.TEEEvidenceBundle
		passes bool // the release match, as the verifier would run it
		want   []string
	}{
		{"accepted on it", "", good, true,
			[]string{"signed for zs-node v1.2.3 — this proxy accepts the image on it",
				goSkeletonDigest + "  [in its release record]", f.Image + "  [in its release record]"}},
		{"accepted on it with a compose we list", skeletonsOf(olderSkeleton) + recordsOn, older, true,
			[]string{"which shipped another compose skeleton — this proxy accepts the image on it",
				olderSkeleton + "  [on zs.tee.trusted_compose_skeletons]", f.Image + "  [in its release record]"}},
		{"with a compose nobody lists", "", older, false,
			[]string{"signed for zs-node v1.2.3, which shipped another compose skeleton\n",
				olderSkeleton + "  [NOT on zs.tee.trusted_compose_skeletons]", refused}},
		{"none published", "", recordedBundle(t, f.Image, ""), false,
			[]string{"none published", refused}},
		{"signed without approval", "", recordedBundle(t, f.Image, f.Unapproved), false,
			[]string{"REFUSED — ", "signer_mismatch", refused}},
		{"for another image", "", recordedBundle(t, otherImage, f.Record), false,
			[]string{"REFUSED — ", "statement_mismatch", refused}},
		{"turned off", "    trust_release_records: false\n", good, false,
			[]string{"not used, because zs.tee.trust_release_records is off", refused}},
		{"lists replaced", skeletonsOf(strings.Repeat("a", 64)), good, false,
			[]string{"not used, because zs.tee.trust_release_records is off", refused}},
		{"lists replaced and records asked for",
			skeletonsOf(strings.Repeat("a", 64)) + recordsOn, good, true,
			[]string{"this proxy accepts the image on it"}},
		{"only records", "    trusted_compose_skeletons: []\n    trusted_node_images: []\n" + recordsOn,
			good, true,
			[]string{"this proxy accepts the image on it", "so a node is accepted only by its release record"}},
		{"the release is listed", skeletonsOf(goSkeletonDigest) + image + recordsOn, good, true,
			[]string{"not used, because the image is on", "[on zs.tee.trusted_node_images]"}},
		// The verifier drops the space, so it takes this one by the list.
		{"the image is listed with a stray space",
			skeletonsOf(goSkeletonDigest) + "    trusted_node_images: [\"" + f.Image + " \"]\n" + recordsOn, good, true,
			[]string{"not used, because the image is on", "[on zs.tee.trusted_node_images]"}},
		{"the release is listed, beside a bad record", skeletonsOf(goSkeletonDigest) + image + recordsOn,
			recordedBundle(t, f.Image, f.Unapproved), true,
			[]string{"REFUSED — ", "not used, because the image is on"}},
		// The verifier reads no record for an image the list names.
		{"only the image is listed", "    trusted_compose_skeletons: []\n" + image + recordsOn, good, false,
			[]string{"not used, because the image is on", "a node on a listed image is refused",
				"[NOT on zs.tee.trusted_compose_skeletons]"}},
		{"the release match is off", "    enforce_compose_skeleton: false\n", good, true,
			[]string{"not used, because the release match is off"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := inspectRecord(t, tc.tee, f.Policy, tc.bundle)
			for _, want := range tc.want {
				if !strings.Contains(out, want) {
					t.Errorf("no %q in:\n%s", want, out)
				}
			}
			// As the violations list prints them: the notes name config keys
			// that end the same way.
			violated := strings.Contains(out, "\n  "+string(attest.ViolationNodeImage)+": ") ||
				strings.Contains(out, "\n  "+string(attest.ViolationComposeSkeleton)+": ")
			if violated == tc.passes {
				t.Errorf("release match violated = %v, want %v:\n%s", violated, !tc.passes, out)
			}
		})
	}
}

// A release list is generated from --json, so an accepted record must not make
// the report claim the lists hold what they don't.
func TestTeeInspect_ReleaseRecordJSON(t *testing.T) {
	f := loadRecordFixture(t)
	var rep teeReport
	out := inspectRecord(t, "", f.Policy, recordedBundle(t, f.Image, f.Record), "--json")
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if !rep.AcceptedByRecord || rep.ReleaseRecordTag != "v1.2.3" || !rep.RecordsTrusted {
		t.Errorf("accepted %v, tag %q, trusted %v", rep.AcceptedByRecord, rep.ReleaseRecordTag, rep.RecordsTrusted)
	}
	if rep.ImageTrusted == nil || *rep.ImageTrusted || rep.SkeletonTrusted == nil || *rep.SkeletonTrusted {
		t.Error("the report says the lists hold a release only its record names")
	}
	if len(rep.Violations) != 0 {
		t.Errorf("violations: %v", rep.Violations)
	}
}

// A saved document carries no record, so the report must not read as this
// proxy's last word on a release newer than its lists.
func TestTeeInspect_FileModeMentionsRecords(t *testing.T) {
	image := "ghcr.io/txnlab/zs-node@sha256:" + strings.Repeat("7", 64)
	path := writeTeeTempFile(t, "app-compose.json", recordedBundle(t, image, "").AppCompose)
	const mention = "not checked, because only a node serves one"
	for _, tc := range []struct {
		name, tee string
		want      bool
	}{
		{"records on", "", true},
		{"records off", "    trust_release_records: false\n", false},
		{"the image is listed", "    trusted_node_images: [\"" + image + "\"]\n    trust_release_records: true\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := ""
			if tc.tee != "" {
				cfg = "zs:\n  tee:\n" + tc.tee
			}
			out, err := runTeeInspectWith(t, writeTeeTempFile(t, "config.yaml", cfg), nil, "--file", path)
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			if got := strings.Contains(out, mention); got != tc.want {
				t.Errorf("mentioned = %v, want %v:\n%s", got, tc.want, out)
			}
		})
	}
}

// People narrow the release lists by editing a copy of this output, so the
// copy must not ask for records that would accept what they removed.
func TestPrintEffective_CopyDoesNotAskForRecords(t *testing.T) {
	cmd := newConfigPrintEffectiveCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--config", ""})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "trust_release_records is not set, so it is true here") {
		t.Errorf("the output doesn't say records are on:\n%.400s", out.String())
	}
	cfg, err := config.LoadBase(writeTeeTempFile(t, "config.yaml", out.String()))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Zs.TEE.TrustsReleaseRecords() {
		t.Error("a copy of the output accepts releases its lists don't name")
	}
}

// Every test above swaps the policy in, so nothing else would notice the
// command checking records against another one.
func TestTeeInspect_ChecksRecordsAgainstOurReleases(t *testing.T) {
	f := loadRecordFixture(t)
	out := inspectRecord(t, "", attest.NodeReleasePolicy(), recordedBundle(t, f.Image, f.Record))
	if !strings.Contains(out, "REFUSED — ") {
		t.Errorf("a record from a made-up Sigstore passed our policy:\n%s", out)
	}
	if _, cmd := teeInspectCmd(); cmd.releases.Repo != "TxnLab/zs-node" || cmd.releases.Environment != "trusted-release" {
		t.Errorf("the command checks records against %+v", cmd.releases)
	}
}
