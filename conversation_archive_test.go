package main

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

const (
	archiveTestUUID      = "0f1e2d3c-4b5a-4968-8776-a5b4c3d2e1f0"
	archiveTestOtherUUID = "11111111-2222-4333-8444-555555555555"
	archiveTestFolder    = "-home-alice-src"
)

// setUpConversationArchiveTest points Claude Code's config folder, and the
// home folder state.db lives under, at fresh temporary folders, and returns
// the projects root.
func setUpConversationArchiveTest(t *testing.T) string {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	configDir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", configDir)
	return filepath.Join(configDir, "projects")
}

// writeArchiveTestFile writes content at a path under the projects root and
// sets its modification time.
func writeArchiveTestFile(t *testing.T, relativePath, content string, modificationTime time.Time) {
	t.Helper()
	absolutePath := filepath.Join(projectsRoot(), filepath.FromSlash(relativePath))
	if err := os.MkdirAll(filepath.Dir(absolutePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(absolutePath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(absolutePath, modificationTime, modificationTime); err != nil {
		t.Fatal(err)
	}
}

// writeArchiveTestConversation writes a transcript recording cwd and two
// folder files, all modified at modificationTime.
func writeArchiveTestConversation(t *testing.T, folder, uuid, cwd string, modificationTime time.Time) {
	t.Helper()
	transcript := `{"type":"user","cwd":"` + cwd + `","sessionId":"` + uuid + `","message":{"role":"user","content":"hello"}}` + "\n"
	writeArchiveTestFile(t, folder+"/"+uuid+".jsonl", transcript, modificationTime)
	writeArchiveTestFile(t, folder+"/"+uuid+"/tool-results/first.txt", "first tool output\n", modificationTime)
	writeArchiveTestFile(t, folder+"/"+uuid+"/subagents/agent-abc.jsonl", `{"type":"assistant"}`+"\n", modificationTime)
}

type archiveTestCommandResult struct {
	exitCode int
	stdout   string
	stderr   string
}

func runArchiveTestCommand(run func(stdout, stderr io.Writer) int) archiveTestCommandResult {
	var stdout, stderr bytes.Buffer
	exitCode := run(&stdout, &stderr)
	return archiveTestCommandResult{exitCode: exitCode, stdout: stdout.String(), stderr: stderr.String()}
}

// snapshotProjectsRoot maps every path under the projects root to its
// content (folders map to "<folder>"), with each modification time.
type archiveTestSnapshotEntry struct {
	content          string
	modificationTime time.Time
	permissions      fs.FileMode
}

func snapshotProjectsRoot(t *testing.T) map[string]archiveTestSnapshotEntry {
	t.Helper()
	snapshot := map[string]archiveTestSnapshotEntry{}
	err := filepath.WalkDir(projectsRoot(), func(absolutePath string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relativePath, err := relativeToProjectsRoot(absolutePath)
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if entry.IsDir() {
			snapshot[relativePath] = archiveTestSnapshotEntry{content: "<folder>", permissions: info.Mode().Perm()}
			return nil
		}
		content, err := os.ReadFile(absolutePath)
		if err != nil {
			return err
		}
		snapshot[relativePath] = archiveTestSnapshotEntry{content: string(content), modificationTime: info.ModTime(), permissions: info.Mode().Perm()}
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return snapshot
}

func TestConversationStatusReportsSaved(t *testing.T) {
	setUpConversationArchiveTest(t)
	writeArchiveTestConversation(t, archiveTestFolder, archiveTestUUID, "/home/alice/src", time.Now())

	for _, testCase := range []struct {
		uuid      string
		wantSaved bool
	}{
		{archiveTestUUID, true},
		{archiveTestOtherUUID, false},
	} {
		result := runArchiveTestCommand(func(stdout, stderr io.Writer) int {
			return runConversationStatus([]string{testCase.uuid}, stdout, stderr)
		})
		if result.exitCode != 0 {
			t.Fatalf("exit %d, stderr %q", result.exitCode, result.stderr)
		}
		want := `{"harness_session_id":"` + testCase.uuid + `","saved":` + map[bool]string{true: "true", false: "false"}[testCase.wantSaved] + "}\n"
		if result.stdout != want {
			t.Fatalf("stdout %q, want %q", result.stdout, want)
		}
	}
}

func TestConversationCommandsRefuseANonUUID(t *testing.T) {
	setUpConversationArchiveTest(t)
	commands := map[string]func(stdout, stderr io.Writer) int{
		"status": func(stdout, stderr io.Writer) int {
			return runConversationStatus([]string{"not-a-uuid"}, stdout, stderr)
		},
		"export": func(stdout, stderr io.Writer) int {
			return runExportConversation([]string{"not-a-uuid"}, stdout, stderr)
		},
		"remove": func(stdout, stderr io.Writer) int {
			return runRemoveConversation([]string{"not-a-uuid", "-unchanged-since", "2026-01-01T00:00:00Z"}, stdout, stderr)
		},
		"restore": func(stdout, stderr io.Writer) int {
			return runRestoreConversation([]string{"not-a-uuid"}, strings.NewReader(""), stdout, stderr)
		},
	}
	for name, command := range commands {
		result := runArchiveTestCommand(command)
		if result.exitCode != 2 || result.stdout != "" || !strings.Contains(result.stderr, "not a Claude Code session uuid") {
			t.Errorf("%s: exit %d, stdout %q, stderr %q; want exit 2 and a uuid complaint", name, result.exitCode, result.stdout, result.stderr)
		}
	}
}

func TestArchiveCandidatesListsOnlyConversationsOlderThanTheCutoff(t *testing.T) {
	setUpConversationArchiveTest(t)
	cutoff := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	old := cutoff.Add(-48*time.Hour + 123456789*time.Nanosecond)

	// All files old: listed.
	writeArchiveTestConversation(t, archiveTestFolder, archiveTestUUID, "/home/alice/src", old)
	// A newer folder file lifts the newest time to just before the cutoff.
	justBefore := cutoff.Add(-time.Nanosecond)
	writeArchiveTestFile(t, archiveTestFolder+"/"+archiveTestUUID+"/tool-results/second.txt", "22", justBefore)
	// Old transcript, but a tool result written at the cutoff: not listed.
	writeArchiveTestConversation(t, archiveTestFolder, archiveTestOtherUUID, "/home/alice/src", old)
	writeArchiveTestFile(t, archiveTestFolder+"/"+archiveTestOtherUUID+"/tool-results/late.txt", "late", cutoff)
	// A transcript with no folder and no recorded cwd, in another project.
	const noCwdUUID = "22222222-3333-4444-8555-666666666666"
	writeArchiveTestFile(t, "-tmp-work/"+noCwdUUID+".jsonl", `{"type":"summary","summary":"x"}`+"\n", old)
	// Things that are not conversations.
	writeArchiveTestFile(t, archiveTestFolder+"/memory/MEMORY.md", "notes", old)
	writeArchiveTestFile(t, archiveTestFolder+"/notes.jsonl", "{}\n", old)
	writeArchiveTestFile(t, archiveTestFolder+"/"+archiveTestUUID+".jsonl.blank-start", "{}\n", old)

	result := runArchiveTestCommand(func(stdout, stderr io.Writer) int {
		return runArchiveCandidates([]string{cutoff.Format(time.RFC3339)}, stdout, stderr)
	})
	if result.exitCode != 0 {
		t.Fatalf("exit %d, stderr %q", result.exitCode, result.stderr)
	}
	var candidates []archiveCandidate
	decoder := json.NewDecoder(strings.NewReader(result.stdout))
	for decoder.More() {
		var candidate archiveCandidate
		if err := decoder.Decode(&candidate); err != nil {
			t.Fatal(err)
		}
		candidates = append(candidates, candidate)
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].HarnessSessionID < candidates[j].HarnessSessionID })

	transcriptBytes := int64(len(`{"type":"user","cwd":"/home/alice/src","sessionId":"` + archiveTestUUID + `","message":{"role":"user","content":"hello"}}` + "\n"))
	want := []archiveCandidate{
		{
			HarnessSessionID:   archiveTestUUID,
			WorkingDir:         "/home/alice/src",
			NewestModification: justBefore.Format(time.RFC3339Nano),
			TotalBytes:         transcriptBytes + int64(len("first tool output\n")) + int64(len(`{"type":"assistant"}`+"\n")) + 2,
			FileCount:          4,
		},
		{
			HarnessSessionID:   noCwdUUID,
			WorkingDir:         "",
			NewestModification: old.Format(time.RFC3339Nano),
			TotalBytes:         int64(len(`{"type":"summary","summary":"x"}` + "\n")),
			FileCount:          1,
		},
	}
	if len(candidates) != len(want) {
		t.Fatalf("candidates %+v, want %+v", candidates, want)
	}
	for i := range want {
		if candidates[i] != want[i] {
			t.Errorf("candidate %d = %+v, want %+v", i, candidates[i], want[i])
		}
	}
	if !strings.Contains(result.stdout, `"working_dir":""`) {
		t.Errorf("an unknown working dir must still be written, as \"\": %s", result.stdout)
	}
}

func TestArchiveCandidatesWithNoProjectsRootIsEmpty(t *testing.T) {
	setUpConversationArchiveTest(t)
	result := runArchiveTestCommand(func(stdout, stderr io.Writer) int {
		return runArchiveCandidates([]string{"2026-03-01T00:00:00Z"}, stdout, stderr)
	})
	if result.exitCode != 0 || result.stdout != "" {
		t.Fatalf("exit %d, stdout %q, stderr %q; want exit 0 and nothing", result.exitCode, result.stdout, result.stderr)
	}
}

func TestArchiveCandidatesFailsOnAConversationInTwoProjectFolders(t *testing.T) {
	setUpConversationArchiveTest(t)
	old := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	writeArchiveTestConversation(t, archiveTestFolder, archiveTestUUID, "/home/alice/src", old)
	writeArchiveTestConversation(t, "-tmp-work", archiveTestUUID, "/tmp/work", old)

	result := runArchiveTestCommand(func(stdout, stderr io.Writer) int {
		return runArchiveCandidates([]string{"2026-03-01T00:00:00Z"}, stdout, stderr)
	})
	if result.exitCode != 1 || result.stdout != "" || !strings.Contains(result.stderr, "-home-alice-src, -tmp-work") {
		t.Fatalf("exit %d, stdout %q, stderr %q; want exit 1 naming both folders and no output", result.exitCode, result.stdout, result.stderr)
	}
}

func TestArchiveCandidatesRefusesABadCutoff(t *testing.T) {
	setUpConversationArchiveTest(t)
	result := runArchiveTestCommand(func(stdout, stderr io.Writer) int {
		return runArchiveCandidates([]string{"last tuesday"}, stdout, stderr)
	})
	if result.exitCode != 2 {
		t.Fatalf("exit %d, stderr %q; want 2", result.exitCode, result.stderr)
	}
}

// readArchiveTestTar returns each entry's name, content and header.
func readArchiveTestTar(t *testing.T, tarBytes []byte) ([]string, map[string]string, map[string]*tar.Header) {
	t.Helper()
	reader := tar.NewReader(bytes.NewReader(tarBytes))
	var names []string
	contents := map[string]string{}
	headers := map[string]*tar.Header{}
	for {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		content, err := io.ReadAll(reader)
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, header.Name)
		contents[header.Name] = string(content)
		headers[header.Name] = header
	}
	return names, contents, headers
}

func TestExportConversationWritesItsFilesRelativeToTheProjectsRoot(t *testing.T) {
	setUpConversationArchiveTest(t)
	modificationTime := time.Date(2026, 1, 2, 3, 4, 5, 678901234, time.UTC)
	writeArchiveTestConversation(t, archiveTestFolder, archiveTestUUID, "/home/alice/src", modificationTime)
	// Another conversation in the same project must not come along.
	writeArchiveTestConversation(t, archiveTestFolder, archiveTestOtherUUID, "/home/alice/src", modificationTime)

	result := runArchiveTestCommand(func(stdout, stderr io.Writer) int {
		return runExportConversation([]string{archiveTestUUID}, stdout, stderr)
	})
	if result.exitCode != 0 {
		t.Fatalf("exit %d, stderr %q", result.exitCode, result.stderr)
	}
	names, contents, headers := readArchiveTestTar(t, []byte(result.stdout))
	wantNames := []string{
		archiveTestFolder + "/" + archiveTestUUID + "/subagents/agent-abc.jsonl",
		archiveTestFolder + "/" + archiveTestUUID + "/tool-results/first.txt",
		archiveTestFolder + "/" + archiveTestUUID + ".jsonl",
	}
	if strings.Join(names, "\n") != strings.Join(wantNames, "\n") {
		t.Fatalf("tar entries %q, want %q (transcript last)", names, wantNames)
	}
	if contents[wantNames[1]] != "first tool output\n" {
		t.Errorf("tool result content %q", contents[wantNames[1]])
	}
	for _, name := range names {
		if !headers[name].ModTime.Equal(modificationTime) {
			t.Errorf("%s: header time %v, want %v to the nanosecond", name, headers[name].ModTime, modificationTime)
		}
		if headers[name].Typeflag != tar.TypeReg {
			t.Errorf("%s: type %q, want a regular file", name, headers[name].Typeflag)
		}
	}
}

func TestExportConversationFailsOnALink(t *testing.T) {
	projects := setUpConversationArchiveTest(t)
	writeArchiveTestConversation(t, archiveTestFolder, archiveTestUUID, "/home/alice/src", time.Now())
	if err := os.Symlink("/etc/hostname", filepath.Join(projects, archiveTestFolder, archiveTestUUID, "tool-results", "link.txt")); err != nil {
		t.Fatal(err)
	}
	result := runArchiveTestCommand(func(stdout, stderr io.Writer) int {
		return runExportConversation([]string{archiveTestUUID}, stdout, stderr)
	})
	if result.exitCode != 1 || !strings.Contains(result.stderr, "link.txt is not a regular file") {
		t.Fatalf("exit %d, stderr %q; want exit 1 naming the link", result.exitCode, result.stderr)
	}
}

func TestExportConversationFailsWhenNotSavedOrSavedTwice(t *testing.T) {
	setUpConversationArchiveTest(t)
	result := runArchiveTestCommand(func(stdout, stderr io.Writer) int {
		return runExportConversation([]string{archiveTestUUID}, stdout, stderr)
	})
	if result.exitCode != 1 || result.stdout != "" || !strings.Contains(result.stderr, "no saved conversation") {
		t.Fatalf("not saved: exit %d, stdout %q, stderr %q", result.exitCode, result.stdout, result.stderr)
	}

	writeArchiveTestConversation(t, archiveTestFolder, archiveTestUUID, "/home/alice/src", time.Now())
	writeArchiveTestConversation(t, "-tmp-work", archiveTestUUID, "/tmp/work", time.Now())
	result = runArchiveTestCommand(func(stdout, stderr io.Writer) int {
		return runExportConversation([]string{archiveTestUUID}, stdout, stderr)
	})
	if result.exitCode != 1 || result.stdout != "" || !strings.Contains(result.stderr, "-home-alice-src, -tmp-work") {
		t.Fatalf("saved twice: exit %d, stdout %q, stderr %q", result.exitCode, result.stdout, result.stderr)
	}
}

func TestRemoveConversationRemovesNothingWhenAFileChangedSinceTheExport(t *testing.T) {
	setUpConversationArchiveTest(t)
	exportedAt := time.Date(2026, 1, 2, 3, 4, 5, 600000000, time.UTC)
	writeArchiveTestConversation(t, archiveTestFolder, archiveTestUUID, "/home/alice/src", exportedAt)
	writeArchiveTestFile(t, archiveTestFolder+"/"+archiveTestUUID+"/tool-results/first.txt", "rewritten", exportedAt.Add(time.Nanosecond))
	before := snapshotProjectsRoot(t)

	result := runArchiveTestCommand(func(stdout, stderr io.Writer) int {
		return runRemoveConversation([]string{archiveTestUUID, "-unchanged-since", exportedAt.Format(time.RFC3339Nano)}, stdout, stderr)
	})
	if result.exitCode != 0 {
		t.Fatalf("exit %d, stderr %q", result.exitCode, result.stderr)
	}
	want := `{"outcome":"changed_since_export","changed_files":["` + archiveTestFolder + "/" + archiveTestUUID + `/tool-results/first.txt"]}` + "\n"
	if result.stdout != want {
		t.Fatalf("stdout %q, want %q", result.stdout, want)
	}
	after := snapshotProjectsRoot(t)
	if len(after) != len(before) {
		t.Fatalf("files changed although nothing should have been removed: before %d entries, after %d", len(before), len(after))
	}
}

func TestRemoveConversationRemovesItsFilesAndOnlyThose(t *testing.T) {
	projects := setUpConversationArchiveTest(t)
	exportedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	writeArchiveTestConversation(t, archiveTestFolder, archiveTestUUID, "/home/alice/src", exportedAt)
	writeArchiveTestConversation(t, archiveTestFolder, archiveTestOtherUUID, "/home/alice/src", exportedAt)
	writeArchiveTestFile(t, archiveTestFolder+"/memory/MEMORY.md", "notes", exportedAt)

	result := runArchiveTestCommand(func(stdout, stderr io.Writer) int {
		return runRemoveConversation([]string{archiveTestUUID, "-unchanged-since", exportedAt.Format(time.RFC3339Nano)}, stdout, stderr)
	})
	if result.exitCode != 0 {
		t.Fatalf("exit %d, stderr %q", result.exitCode, result.stderr)
	}
	if result.stdout != `{"outcome":"removed","removed_files":3}`+"\n" {
		t.Fatalf("stdout %q", result.stdout)
	}
	for _, gone := range []string{archiveTestUUID + ".jsonl", archiveTestUUID} {
		if _, err := os.Lstat(filepath.Join(projects, archiveTestFolder, gone)); !os.IsNotExist(err) {
			t.Errorf("%s still there (err %v)", gone, err)
		}
	}
	for _, kept := range []string{archiveTestOtherUUID + ".jsonl", archiveTestOtherUUID + "/tool-results/first.txt", "memory/MEMORY.md"} {
		if _, err := os.Lstat(filepath.Join(projects, archiveTestFolder, kept)); err != nil {
			t.Errorf("%s was removed: %v", kept, err)
		}
	}
}

func TestRemoveConversationNeedsUnchangedSince(t *testing.T) {
	setUpConversationArchiveTest(t)
	for _, args := range [][]string{
		{archiveTestUUID},
		{archiveTestUUID, "-unchanged-since"},
		{archiveTestUUID, "-unchanged-since", "yesterday"},
		{archiveTestUUID, "-unchanged-since", "2026-01-01T00:00:00Z", "extra"},
	} {
		result := runArchiveTestCommand(func(stdout, stderr io.Writer) int {
			return runRemoveConversation(args, stdout, stderr)
		})
		if result.exitCode != 2 {
			t.Errorf("%q: exit %d, stderr %q; want 2", args, result.exitCode, result.stderr)
		}
	}
}

func exportArchiveTestConversation(t *testing.T, uuid string) []byte {
	t.Helper()
	result := runArchiveTestCommand(func(stdout, stderr io.Writer) int {
		return runExportConversation([]string{uuid}, stdout, stderr)
	})
	if result.exitCode != 0 {
		t.Fatalf("export: exit %d, stderr %q", result.exitCode, result.stderr)
	}
	return []byte(result.stdout)
}

func restoreArchiveTestConversation(uuid string, tarBytes []byte) archiveTestCommandResult {
	return runArchiveTestCommand(func(stdout, stderr io.Writer) int {
		return runRestoreConversation([]string{uuid}, bytes.NewReader(tarBytes), stdout, stderr)
	})
}

func TestExportRemoveRestoreGivesBackIdenticalFiles(t *testing.T) {
	setUpConversationArchiveTest(t)
	modificationTime := time.Date(2026, 1, 2, 3, 4, 5, 678901234, time.UTC)
	writeArchiveTestConversation(t, archiveTestFolder, archiveTestUUID, "/home/alice/src", modificationTime)
	writeArchiveTestFile(t, archiveTestFolder+"/"+archiveTestUUID+"/tool-results/"+strings.Repeat("long-name-", 20)+".bin", string([]byte{0, 1, 2, 255, '\n'}), modificationTime.Add(-time.Hour))
	writeArchiveTestFile(t, archiveTestFolder+"/"+archiveTestUUID+"/tool-results/empty.txt", "", modificationTime.Add(-2*time.Hour))
	original := snapshotProjectsRoot(t)

	tarBytes := exportArchiveTestConversation(t, archiveTestUUID)
	removed := runArchiveTestCommand(func(stdout, stderr io.Writer) int {
		return runRemoveConversation([]string{archiveTestUUID, "-unchanged-since", modificationTime.Format(time.RFC3339Nano)}, stdout, stderr)
	})
	if removed.stdout != `{"outcome":"removed","removed_files":5}`+"\n" {
		t.Fatalf("remove: exit %d, stdout %q, stderr %q", removed.exitCode, removed.stdout, removed.stderr)
	}
	if saved, err := conversationSavedUnderProjectsRoot(archiveTestUUID); err != nil || saved {
		t.Fatalf("conversation still saved after remove (err %v)", err)
	}

	restored := restoreArchiveTestConversation(archiveTestUUID, tarBytes)
	if restored.exitCode != 0 || restored.stdout != `{"outcome":"restored","restored_files":5}`+"\n" {
		t.Fatalf("restore: exit %d, stdout %q, stderr %q", restored.exitCode, restored.stdout, restored.stderr)
	}
	after := snapshotProjectsRoot(t)
	for relativePath, want := range original {
		got, ok := after[relativePath]
		if !ok {
			t.Errorf("%s missing after restore", relativePath)
			continue
		}
		if got.content != want.content {
			t.Errorf("%s: content differs after restore", relativePath)
		}
		if !got.modificationTime.Equal(want.modificationTime) {
			t.Errorf("%s: modified %v after restore, want %v", relativePath, got.modificationTime, want.modificationTime)
		}
	}
	for relativePath, got := range after {
		if _, ok := original[relativePath]; !ok {
			t.Errorf("%s appeared after restore", relativePath)
		}
		wantPermissions := fs.FileMode(0o600)
		if got.content == "<folder>" {
			wantPermissions = 0o700
		}
		// The project folder itself was not removed, so it keeps its mode.
		if relativePath != archiveTestFolder && relativePath != "." && got.permissions != wantPermissions {
			t.Errorf("%s: permissions %v, want %v", relativePath, got.permissions, wantPermissions)
		}
	}
	if saved, err := conversationSavedUnderProjectsRoot(archiveTestUUID); err != nil || !saved {
		t.Fatalf("conversation not saved after restore (err %v)", err)
	}
	// The staging folder is gone.
	leftovers, err := filepath.Glob(filepath.Join(claudeConfigDir(), ".llm-bridge-claudecode-restore-*"))
	if err != nil || len(leftovers) != 0 {
		t.Fatalf("staging folders left behind: %v (err %v)", leftovers, err)
	}
}

func TestRestoreConversationRefusesWhenAlreadySaved(t *testing.T) {
	setUpConversationArchiveTest(t)
	writeArchiveTestConversation(t, archiveTestFolder, archiveTestUUID, "/home/alice/src", time.Now())
	tarBytes := exportArchiveTestConversation(t, archiveTestUUID)
	before := snapshotProjectsRoot(t)

	result := restoreArchiveTestConversation(archiveTestUUID, tarBytes)
	if result.exitCode != 1 || !strings.Contains(result.stderr, "already saved") {
		t.Fatalf("exit %d, stderr %q; want a refusal", result.exitCode, result.stderr)
	}
	if after := snapshotProjectsRoot(t); len(after) != len(before) {
		t.Fatalf("restore wrote something although it refused")
	}
}

// archiveTestTarEntry is one entry for a hand-made tar.
type archiveTestTarEntry struct {
	name     string
	typeflag byte
	content  string
	linkname string
}

func buildArchiveTestTar(t *testing.T, entries []archiveTestTarEntry) []byte {
	t.Helper()
	var buffer bytes.Buffer
	writer := tar.NewWriter(&buffer)
	for _, entry := range entries {
		header := &tar.Header{Name: entry.name, Typeflag: entry.typeflag, Mode: 0o644, ModTime: time.Now(), Linkname: entry.linkname}
		if entry.typeflag == tar.TypeReg {
			header.Size = int64(len(entry.content))
		}
		if err := writer.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if entry.typeflag == tar.TypeReg {
			if _, err := writer.Write([]byte(entry.content)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func TestRestoreConversationRefusesATarOfTheWrongShape(t *testing.T) {
	transcript := archiveTestTarEntry{name: archiveTestFolder + "/" + archiveTestUUID + ".jsonl", typeflag: tar.TypeReg, content: "{}\n"}
	file := func(name string) archiveTestTarEntry {
		return archiveTestTarEntry{name: name, typeflag: tar.TypeReg, content: "x"}
	}
	cases := map[string][]archiveTestTarEntry{
		"empty tar":            {},
		"no transcript":        {file(archiveTestFolder + "/" + archiveTestUUID + "/tool-results/a.txt")},
		"two transcripts":      {transcript, transcript},
		"another uuid":         {transcript, file(archiveTestFolder + "/" + archiveTestOtherUUID + ".jsonl")},
		"another uuid folder":  {transcript, file(archiveTestFolder + "/" + archiveTestOtherUUID + "/a.txt")},
		"two project folders":  {transcript, file("-tmp-work/" + archiveTestUUID + "/a.txt")},
		"climbing out":         {transcript, file(archiveTestFolder + "/" + archiveTestUUID + "/../../escape.txt")},
		"dot dot folder":       {file("../" + archiveTestUUID + ".jsonl")},
		"absolute path":        {file("/" + archiveTestFolder + "/" + archiveTestUUID + ".jsonl")},
		"transcript at root":   {file(archiveTestUUID + ".jsonl")},
		"file beside it":       {transcript, file(archiveTestFolder + "/notes.txt")},
		"unclean path":         {transcript, file(archiveTestFolder + "/" + archiveTestUUID + "//a.txt")},
		"symbolic link":        {transcript, {name: archiveTestFolder + "/" + archiveTestUUID + "/link", typeflag: tar.TypeSymlink, linkname: "/etc/passwd"}},
		"hard link":            {transcript, {name: archiveTestFolder + "/" + archiveTestUUID + "/link", typeflag: tar.TypeLink, linkname: transcript.name}},
		"folder entry":         {transcript, {name: archiveTestFolder + "/" + archiveTestUUID + "/tool-results/", typeflag: tar.TypeDir}},
		"bad entry after good": {file(archiveTestFolder + "/" + archiveTestUUID + "/a.txt"), transcript, file(archiveTestFolder + "/" + archiveTestUUID + "/../x")},
	}
	for name, entries := range cases {
		t.Run(name, func(t *testing.T) {
			setUpConversationArchiveTest(t)
			result := restoreArchiveTestConversation(archiveTestUUID, buildArchiveTestTar(t, entries))
			if result.exitCode == 0 {
				t.Fatalf("restore accepted it: stdout %q", result.stdout)
			}
			t.Logf("refused: %s", strings.TrimSpace(result.stderr))
			if result.stdout != "" {
				t.Errorf("stdout %q, want nothing", result.stdout)
			}
			for relativePath, entry := range snapshotProjectsRoot(t) {
				if entry.content != "<folder>" {
					t.Errorf("restore wrote %s although it refused", relativePath)
				}
			}
			leftovers, _ := filepath.Glob(filepath.Join(claudeConfigDir(), ".llm-bridge-claudecode-restore-*"))
			if len(leftovers) != 0 {
				t.Errorf("staging folders left behind: %v", leftovers)
			}
		})
	}
}

// A restore that stopped after its folder files and before its transcript
// left those files behind; running it again must finish the job.
func TestRestoreConversationFinishesAfterAnInterruptedRestore(t *testing.T) {
	setUpConversationArchiveTest(t)
	modificationTime := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	writeArchiveTestConversation(t, archiveTestFolder, archiveTestUUID, "/home/alice/src", modificationTime)
	tarBytes := exportArchiveTestConversation(t, archiveTestUUID)
	if err := os.Remove(filepath.Join(projectsRoot(), archiveTestFolder, archiveTestUUID+".jsonl")); err != nil {
		t.Fatal(err)
	}

	result := restoreArchiveTestConversation(archiveTestUUID, tarBytes)
	if result.exitCode != 0 || result.stdout != `{"outcome":"restored","restored_files":3}`+"\n" {
		t.Fatalf("exit %d, stdout %q, stderr %q", result.exitCode, result.stdout, result.stderr)
	}
}

// The server imports old archives by pointing CLAUDE_CONFIG_DIR at an
// unpacked copy. state.db still records absolute paths under the live config
// folder, so a command that asked it would read, or delete, the live file of
// a uuid that is in both places. Every command must look only under the
// projects root.
func TestConversationCommandsIgnoreTheRolloutPathStateDBRecords(t *testing.T) {
	setUpConversationArchiveTest(t)
	old := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	liveConfigDir := t.TempDir()
	liveTranscript := filepath.Join(liveConfigDir, "projects", archiveTestFolder, archiveTestUUID+".jsonl")
	if err := os.MkdirAll(filepath.Dir(liveTranscript), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(liveTranscript, []byte(`{"type":"user","cwd":"/home/alice/src"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(liveTranscript, old, old); err != nil {
		t.Fatal(err)
	}
	st, err := OpenState(DefaultStatePath())
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertSession("br_test", archiveTestUUID); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertRollout(RolloutRow{HarnessSessionID: archiveTestUUID, BridgeSessionID: "br_test", RolloutPath: liveTranscript, Sequence: 1, Kind: "start"}); err != nil {
		t.Fatal(err)
	}
	st.Close()
	if conversationSaved(nil, archiveTestUUID) || !conversationSaved(mustOpenArchiveTestState(t), archiveTestUUID) {
		t.Fatal("test setup: conversationSaved should see the state.db row and nothing else")
	}

	status := runArchiveTestCommand(func(stdout, stderr io.Writer) int {
		return runConversationStatus([]string{archiveTestUUID}, stdout, stderr)
	})
	if status.stdout != `{"harness_session_id":"`+archiveTestUUID+`","saved":false}`+"\n" {
		t.Errorf("status: exit %d, stdout %q, stderr %q; want saved false", status.exitCode, status.stdout, status.stderr)
	}
	candidates := runArchiveTestCommand(func(stdout, stderr io.Writer) int {
		return runArchiveCandidates([]string{"2026-03-01T00:00:00Z"}, stdout, stderr)
	})
	if candidates.exitCode != 0 || candidates.stdout != "" {
		t.Errorf("candidates: exit %d, stdout %q, stderr %q; want none", candidates.exitCode, candidates.stdout, candidates.stderr)
	}
	export := runArchiveTestCommand(func(stdout, stderr io.Writer) int {
		return runExportConversation([]string{archiveTestUUID}, stdout, stderr)
	})
	if export.exitCode != 1 || export.stdout != "" {
		t.Errorf("export: exit %d, stdout %d bytes; want a failure and no tar", export.exitCode, len(export.stdout))
	}
	remove := runArchiveTestCommand(func(stdout, stderr io.Writer) int {
		return runRemoveConversation([]string{archiveTestUUID, "-unchanged-since", "2026-03-01T00:00:00Z"}, stdout, stderr)
	})
	if remove.exitCode != 1 {
		t.Errorf("remove: exit %d, stdout %q; want a failure", remove.exitCode, remove.stdout)
	}
	if _, err := os.Stat(liveTranscript); err != nil {
		t.Fatalf("the live transcript outside CLAUDE_CONFIG_DIR is gone: %v", err)
	}

	// Restore is not refused by the row either: the conversation is not
	// under this projects root.
	tarBytes := buildArchiveTestTar(t, []archiveTestTarEntry{{name: archiveTestFolder + "/" + archiveTestUUID + ".jsonl", typeflag: tar.TypeReg, content: "{}\n"}})
	restore := restoreArchiveTestConversation(archiveTestUUID, tarBytes)
	if restore.exitCode != 0 {
		t.Errorf("restore: exit %d, stderr %q; want it restored", restore.exitCode, restore.stderr)
	}
}

func mustOpenArchiveTestState(t *testing.T) *State {
	t.Helper()
	st, err := OpenState(DefaultStatePath())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}
