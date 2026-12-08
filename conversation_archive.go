package main

import (
	"archive/tar"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

// Commands that let llm-bridge-server move old conversations off this host
// and put them back before a session resumes.
//
// On 2026-12-02 a one-off script moved every transcript older than 7 days off
// the host. When one of those sessions later resumed, the harness found no
// transcript and started Claude Code with a blank conversation under the same
// id (the --session-id branch in handler.go), and nothing said so. These
// commands give the server what it needs to keep an archive and to restore
// from it, without any layer above this one learning where Claude Code keeps
// its files: every path they take or print is relative to the projects root.
//
// A conversation is <projects root>/<project folder>/<uuid>.jsonl plus, when
// Claude Code made one, the folder <project folder>/<uuid>/ (tool results,
// subagent transcripts). The .jsonl is what makes it exist. So restore writes
// it last and remove deletes it first, and a crash part-way through either
// leaves no transcript whose tool results are missing.
//
// These commands find files only by walking projectsRoot(), which honors
// CLAUDE_CONFIG_DIR, and never through the rollout paths state.db records:
// those are absolute paths under whichever config folder was live when they
// were written. The server runs an import with CLAUDE_CONFIG_DIR pointed at an
// unpacked copy of an old archive, and for a uuid in both places a state.db
// path would make export read the live file and remove delete it. So "saved"
// here is not conversationSaved, which asks state.db first; handler.go's
// resume keeps using that.
//
// Every command writes its answer as JSON on stdout and exits 0, or writes one
// sentence to stderr and exits non-zero: 2 for bad arguments, 1 for anything
// else.

// conversationStatusAnswer is -conversation-status's answer.
type conversationStatusAnswer struct {
	HarnessSessionID string `json:"harness_session_id"`
	Saved            bool   `json:"saved"`
}

// archiveCandidate is one line of -archive-candidates's answer.
type archiveCandidate struct {
	HarnessSessionID   string `json:"harness_session_id"`
	WorkingDir         string `json:"working_dir"`
	NewestModification string `json:"newest_modification"`
	TotalBytes         int64  `json:"total_bytes"`
	FileCount          int    `json:"file_count"`
}

// conversationChangedSinceExportAnswer is -remove-conversation's answer when
// it removed nothing because a file changed after the export.
type conversationChangedSinceExportAnswer struct {
	Outcome      string   `json:"outcome"`
	ChangedFiles []string `json:"changed_files"`
}

// conversationRemovedAnswer is -remove-conversation's answer when it removed
// the conversation.
type conversationRemovedAnswer struct {
	Outcome      string `json:"outcome"`
	RemovedFiles int    `json:"removed_files"`
}

// conversationRestoredAnswer is -restore-conversation's answer.
type conversationRestoredAnswer struct {
	Outcome       string `json:"outcome"`
	RestoredFiles int    `json:"restored_files"`
}

const (
	outcomeChangedSinceExport = "changed_since_export"
	outcomeRemoved            = "removed"
	outcomeRestored           = "restored"
)

// usageError is a failure caused by the command's arguments. It exits 2.
type usageError struct{ message string }

func (e usageError) Error() string { return e.message }

// finishConversationCommand prints answer as one JSON line, or err as one
// sentence on stderr, and returns the exit code.
func finishConversationCommand(command string, answer any, err error, stdout, stderr io.Writer) int {
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", command, err)
		var usage usageError
		if errors.As(err, &usage) {
			return 2
		}
		return 1
	}
	if err := json.NewEncoder(stdout).Encode(answer); err != nil {
		fmt.Fprintf(stderr, "%s: write answer: %v\n", command, err)
		return 1
	}
	return 0
}

// parseConversationUUID checks the uuid argument every command takes first.
func parseConversationUUID(argument string) (string, error) {
	if !isClaudeSessionUUID(argument) {
		return "", usageError{fmt.Sprintf("%q is not a Claude Code session uuid", argument)}
	}
	return argument, nil
}

// parseUUIDAndOneFlag reads "<uuid> -<flagName> <value>", the shape of
// -remove-conversation's and -rebuild-conversation's arguments.
func parseUUIDAndOneFlag(command string, args []string, flagName string) (uuid, value string, err error) {
	if len(args) == 0 {
		return "", "", usageError{fmt.Sprintf("usage: %s <uuid> -%s <value>", command, flagName)}
	}
	uuid, err = parseConversationUUID(args[0])
	if err != nil {
		return "", "", err
	}
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.StringVar(&value, flagName, "", "")
	if err := flags.Parse(args[1:]); err != nil {
		return "", "", usageError{err.Error()}
	}
	if flags.NArg() != 0 {
		return "", "", usageError{fmt.Sprintf("unexpected arguments %q", flags.Args())}
	}
	if value == "" {
		return "", "", usageError{fmt.Sprintf("-%s is required", flagName)}
	}
	return uuid, value, nil
}

// runConversationStatus is -conversation-status <uuid>.
func runConversationStatus(args []string, stdout, stderr io.Writer) int {
	answer, err := conversationStatus(args)
	return finishConversationCommand("-conversation-status", answer, err, stdout, stderr)
}

func conversationStatus(args []string) (conversationStatusAnswer, error) {
	if len(args) != 1 {
		return conversationStatusAnswer{}, usageError{"usage: -conversation-status <uuid>"}
	}
	uuid, err := parseConversationUUID(args[0])
	if err != nil {
		return conversationStatusAnswer{}, err
	}
	saved, err := conversationSavedUnderProjectsRoot(uuid)
	if err != nil {
		return conversationStatusAnswer{}, err
	}
	return conversationStatusAnswer{HarnessSessionID: uuid, Saved: saved}, nil
}

// conversationSavedUnderProjectsRoot reports whether any project folder under
// the projects root holds <uuid>.jsonl. It is what Claude Code's --resume
// looks for, found without state.db (see the file's header comment).
func conversationSavedUnderProjectsRoot(uuid string) (bool, error) {
	folders, err := findConversationProjectFolders(uuid)
	if err != nil {
		return false, err
	}
	return len(folders) > 0, nil
}

// conversationFile is one regular file of a saved conversation.
type conversationFile struct {
	// relativePath is the file's path under the projects root, with "/"
	// between its parts. It is the only form of the path a caller sees.
	relativePath     string
	absolutePath     string
	size             int64
	modificationTime time.Time
}

// savedConversation is every file and folder one conversation has on disk.
type savedConversation struct {
	uuid              string
	projectFolderName string
	transcript        conversationFile
	// folderFiles are the regular files under <project folder>/<uuid>/.
	folderFiles []conversationFile
	// folderDirectories are <project folder>/<uuid>/ and every directory
	// under it, each parent before its children. Empty when there is no
	// such folder.
	folderDirectories []string
}

// allFiles is the transcript and every folder file, the transcript first.
func (c savedConversation) allFiles() []conversationFile {
	return append([]conversationFile{c.transcript}, c.folderFiles...)
}

// newestModification is the latest modification time of any of its files.
func (c savedConversation) newestModification() time.Time {
	newest := c.transcript.modificationTime
	for _, file := range c.folderFiles {
		if file.modificationTime.After(newest) {
			newest = file.modificationTime
		}
	}
	return newest
}

// totalBytes is the size of all its files together.
func (c savedConversation) totalBytes() int64 {
	total := c.transcript.size
	for _, file := range c.folderFiles {
		total += file.size
	}
	return total
}

// findConversationProjectFolders returns the name of every project folder
// that holds <uuid>.jsonl. A <uuid>.jsonl that is not a regular file is an
// error: nothing here follows links or reads devices.
func findConversationProjectFolders(uuid string) ([]string, error) {
	entries, err := os.ReadDir(projectsRoot())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var folders []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		info, err := os.Lstat(filepath.Join(projectsRoot(), entry.Name(), uuid+".jsonl"))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("%s/%s.jsonl is not a regular file", entry.Name(), uuid)
		}
		folders = append(folders, entry.Name())
	}
	return folders, nil
}

// findSavedConversation returns the one project folder holding the
// conversation, and fails when there is none or more than one.
func findSavedConversation(uuid string) (savedConversation, error) {
	folders, err := findConversationProjectFolders(uuid)
	if err != nil {
		return savedConversation{}, err
	}
	switch len(folders) {
	case 0:
		return savedConversation{}, fmt.Errorf("no saved conversation %s", uuid)
	case 1:
		return listSavedConversation(folders[0], uuid)
	default:
		return savedConversation{}, fmt.Errorf("conversation %s is saved in more than one project folder: %s", uuid, strings.Join(folders, ", "))
	}
}

// listSavedConversation stats every file of the conversation in one project
// folder. A link, or anything else that is neither a regular file nor a
// directory, is an error, so that an export never follows a link out of the
// projects root.
func listSavedConversation(projectFolderName, uuid string) (savedConversation, error) {
	conversation := savedConversation{uuid: uuid, projectFolderName: projectFolderName}
	transcript, err := statConversationFile(path.Join(projectFolderName, uuid+".jsonl"))
	if err != nil {
		return savedConversation{}, err
	}
	conversation.transcript = transcript

	folder := filepath.Join(projectsRoot(), projectFolderName, uuid)
	folderInfo, err := os.Lstat(folder)
	if errors.Is(err, fs.ErrNotExist) {
		return conversation, nil
	}
	if err != nil {
		return savedConversation{}, err
	}
	if !folderInfo.IsDir() {
		return savedConversation{}, fmt.Errorf("%s/%s is not a folder", projectFolderName, uuid)
	}
	walkErr := filepath.WalkDir(folder, func(absolutePath string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relativePath, err := relativeToProjectsRoot(absolutePath)
		if err != nil {
			return err
		}
		switch {
		case entry.IsDir():
			conversation.folderDirectories = append(conversation.folderDirectories, absolutePath)
			return nil
		case entry.Type().IsRegular():
			file, err := statConversationFile(relativePath)
			if err != nil {
				return err
			}
			conversation.folderFiles = append(conversation.folderFiles, file)
			return nil
		default:
			return fmt.Errorf("%s is not a regular file (mode %s)", relativePath, entry.Type())
		}
	})
	if walkErr != nil {
		return savedConversation{}, walkErr
	}
	return conversation, nil
}

// statConversationFile stats one file given by its path under the projects
// root, and fails unless it is a regular file.
func statConversationFile(relativePath string) (conversationFile, error) {
	absolutePath := filepath.Join(projectsRoot(), filepath.FromSlash(relativePath))
	info, err := os.Lstat(absolutePath)
	if err != nil {
		return conversationFile{}, err
	}
	if !info.Mode().IsRegular() {
		return conversationFile{}, fmt.Errorf("%s is not a regular file (mode %s)", relativePath, info.Mode().Type())
	}
	return conversationFile{
		relativePath:     relativePath,
		absolutePath:     absolutePath,
		size:             info.Size(),
		modificationTime: info.ModTime(),
	}, nil
}

func relativeToProjectsRoot(absolutePath string) (string, error) {
	relativePath, err := filepath.Rel(projectsRoot(), absolutePath)
	if err != nil {
		return "", err
	}
	return filepath.ToSlash(relativePath), nil
}

// runArchiveCandidates is -archive-candidates <cutoff>.
func runArchiveCandidates(args []string, stdout, stderr io.Writer) int {
	candidates, err := archiveCandidatesFromArguments(args)
	if err != nil {
		return finishConversationCommand("-archive-candidates", nil, err, stdout, stderr)
	}
	encoder := json.NewEncoder(stdout)
	for _, candidate := range candidates {
		if err := encoder.Encode(candidate); err != nil {
			fmt.Fprintf(stderr, "-archive-candidates: write answer: %v\n", err)
			return 1
		}
	}
	return 0
}

func archiveCandidatesFromArguments(args []string) ([]archiveCandidate, error) {
	if len(args) != 1 {
		return nil, usageError{"usage: -archive-candidates <cutoff, RFC 3339>"}
	}
	cutoff, err := time.Parse(time.RFC3339Nano, args[0])
	if err != nil {
		return nil, usageError{err.Error()}
	}
	return findArchiveCandidates(cutoff)
}

// findArchiveCandidates lists every conversation whose files were all last
// modified before cutoff. It collects the whole list before answering, so a
// failure part-way prints nothing rather than half a list.
//
// A conversation saved in two project folders fails the whole listing: export
// refuses it, and it is a fault for a person to look at, not one to archive
// around.
func findArchiveCandidates(cutoff time.Time) ([]archiveCandidate, error) {
	conversationsByUUID, uuidsInOrder, err := findAllSavedConversationFolders()
	if err != nil {
		return nil, err
	}
	candidates := []archiveCandidate{}
	for _, uuid := range uuidsInOrder {
		folders := conversationsByUUID[uuid]
		if len(folders) > 1 {
			return nil, fmt.Errorf("conversation %s is saved in more than one project folder: %s", uuid, strings.Join(folders, ", "))
		}
		conversation, err := listSavedConversation(folders[0], uuid)
		if err != nil {
			return nil, err
		}
		newest := conversation.newestModification()
		if !newest.Before(cutoff) {
			continue
		}
		workingDir, err := readRecordedWorkingDir(conversation.transcript.absolutePath)
		if err != nil {
			return nil, err
		}
		candidates = append(candidates, archiveCandidate{
			HarnessSessionID:   uuid,
			WorkingDir:         workingDir,
			NewestModification: newest.UTC().Format(time.RFC3339Nano),
			TotalBytes:         conversation.totalBytes(),
			FileCount:          len(conversation.folderFiles) + 1,
		})
	}
	return candidates, nil
}

// findAllSavedConversationFolders maps every conversation uuid under the
// projects root to the project folders holding its .jsonl. Only a
// <project folder>/<uuid>.jsonl whose name is a uuid counts; memory folders,
// subagent transcripts and anything else are not conversations.
func findAllSavedConversationFolders() (map[string][]string, []string, error) {
	projectEntries, err := os.ReadDir(projectsRoot())
	if errors.Is(err, fs.ErrNotExist) {
		return map[string][]string{}, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	conversationsByUUID := map[string][]string{}
	var uuidsInOrder []string
	for _, projectEntry := range projectEntries {
		if !projectEntry.IsDir() {
			continue
		}
		entries, err := os.ReadDir(filepath.Join(projectsRoot(), projectEntry.Name()))
		if err != nil {
			return nil, nil, err
		}
		for _, entry := range entries {
			uuid, isTranscriptName := strings.CutSuffix(entry.Name(), ".jsonl")
			if !isTranscriptName || !isClaudeSessionUUID(uuid) {
				continue
			}
			if !entry.Type().IsRegular() {
				return nil, nil, fmt.Errorf("%s/%s is not a regular file (mode %s)", projectEntry.Name(), entry.Name(), entry.Type())
			}
			if _, seen := conversationsByUUID[uuid]; !seen {
				uuidsInOrder = append(uuidsInOrder, uuid)
			}
			conversationsByUUID[uuid] = append(conversationsByUUID[uuid], projectEntry.Name())
		}
	}
	return conversationsByUUID, uuidsInOrder, nil
}

// runExportConversation is -export-conversation <uuid>. Its answer is a tar,
// not JSON.
func runExportConversation(args []string, stdout, stderr io.Writer) int {
	if err := exportConversationFromArguments(args, stdout); err != nil {
		return finishConversationCommand("-export-conversation", nil, err, stdout, stderr)
	}
	return 0
}

func exportConversationFromArguments(args []string, stdout io.Writer) error {
	if len(args) != 1 {
		return usageError{"usage: -export-conversation <uuid>"}
	}
	uuid, err := parseConversationUUID(args[0])
	if err != nil {
		return err
	}
	conversation, err := findSavedConversation(uuid)
	if err != nil {
		return err
	}
	return writeConversationTar(conversation, stdout)
}

// writeConversationTar writes every file of the conversation as an
// uncompressed POSIX (pax) tar, named relative to the projects root, with
// each file's modification time to the nanosecond. The folder files come
// first and the transcript last, the order restore writes them in.
func writeConversationTar(conversation savedConversation, output io.Writer) error {
	writer := tar.NewWriter(output)
	files := append(append([]conversationFile{}, conversation.folderFiles...), conversation.transcript)
	for _, file := range files {
		if err := writeConversationFileToTar(writer, file); err != nil {
			return err
		}
	}
	return writer.Close()
}

// writeConversationFileToTar adds one file. It takes the size and time from
// the open file rather than the earlier listing, so a file that grew since
// then is written as it was when opened and its header still matches.
func writeConversationFileToTar(writer *tar.Writer, file conversationFile) error {
	opened, err := os.Open(file.absolutePath)
	if err != nil {
		return err
	}
	defer opened.Close()
	info, err := opened.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file (mode %s)", file.relativePath, info.Mode().Type())
	}
	header := &tar.Header{
		Typeflag: tar.TypeReg,
		Name:     file.relativePath,
		Size:     info.Size(),
		Mode:     0o600,
		ModTime:  info.ModTime(),
		Format:   tar.FormatPAX,
	}
	if err := writer.WriteHeader(header); err != nil {
		return fmt.Errorf("write tar header for %s: %w", file.relativePath, err)
	}
	copied, err := io.Copy(writer, io.LimitReader(opened, info.Size()))
	if err != nil {
		return fmt.Errorf("write %s into the tar: %w", file.relativePath, err)
	}
	if copied != info.Size() {
		return fmt.Errorf("%s shrank while being written: %d of %d bytes", file.relativePath, copied, info.Size())
	}
	return nil
}

// runRemoveConversation is -remove-conversation <uuid> -unchanged-since <time>.
func runRemoveConversation(args []string, stdout, stderr io.Writer) int {
	answer, err := removeConversationFromArguments(args)
	return finishConversationCommand("-remove-conversation", answer, err, stdout, stderr)
}

func removeConversationFromArguments(args []string) (any, error) {
	uuid, unchangedSinceText, err := parseUUIDAndOneFlag("-remove-conversation", args, "unchanged-since")
	if err != nil {
		return nil, err
	}
	unchangedSince, err := time.Parse(time.RFC3339Nano, unchangedSinceText)
	if err != nil {
		return nil, usageError{err.Error()}
	}
	return removeConversation(uuid, unchangedSince)
}

// removeConversation deletes every file of the conversation, unless one of
// them was modified after unchangedSince; then it deletes nothing and names
// the changed files.
//
// It deletes only the files it listed and then the emptied folders, never a
// whole tree: a file written after the listing makes its folder non-empty, and
// the removal fails on it instead of deleting what was never checked. The
// transcript goes first (see the file's header comment).
func removeConversation(uuid string, unchangedSince time.Time) (any, error) {
	conversation, err := findSavedConversation(uuid)
	if err != nil {
		return nil, err
	}
	var changedFiles []string
	for _, file := range conversation.allFiles() {
		if file.modificationTime.After(unchangedSince) {
			changedFiles = append(changedFiles, file.relativePath)
		}
	}
	if len(changedFiles) > 0 {
		return conversationChangedSinceExportAnswer{Outcome: outcomeChangedSinceExport, ChangedFiles: changedFiles}, nil
	}

	for _, file := range conversation.allFiles() {
		if err := os.Remove(file.absolutePath); err != nil {
			return nil, err
		}
	}
	for i := len(conversation.folderDirectories) - 1; i >= 0; i-- {
		if err := os.Remove(conversation.folderDirectories[i]); err != nil {
			return nil, fmt.Errorf("remove folder after removing its files: %w", err)
		}
	}
	return conversationRemovedAnswer{Outcome: outcomeRemoved, RemovedFiles: len(conversation.allFiles())}, nil
}

// runRestoreConversation is -restore-conversation <uuid>, with the tar that
// -export-conversation wrote on stdin.
func runRestoreConversation(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	answer, err := restoreConversationFromArguments(args, stdin)
	return finishConversationCommand("-restore-conversation", answer, err, stdout, stderr)
}

func restoreConversationFromArguments(args []string, stdin io.Reader) (conversationRestoredAnswer, error) {
	if len(args) != 1 {
		return conversationRestoredAnswer{}, usageError{"usage: -restore-conversation <uuid> < export.tar"}
	}
	uuid, err := parseConversationUUID(args[0])
	if err != nil {
		return conversationRestoredAnswer{}, err
	}
	saved, err := conversationSavedUnderProjectsRoot(uuid)
	if err != nil {
		return conversationRestoredAnswer{}, err
	}
	if saved {
		return conversationRestoredAnswer{}, fmt.Errorf("conversation %s is already saved; restoring would overwrite it", uuid)
	}
	return restoreConversation(uuid, stdin)
}

// stagedConversationFile is one file read from the tar into the staging
// folder, waiting to be moved into place.
type stagedConversationFile struct {
	stagedPath string
	// pathInsideProjectFolder is "<uuid>.jsonl" or "<uuid>/<relative path>".
	pathInsideProjectFolder string
}

// restoreConversation reads the whole tar into a staging folder first, and
// moves anything into the projects root only once every entry has passed its
// checks, so a refused tar writes nothing there. The staging folder sits in
// Claude Code's config folder rather than under the projects root, where
// discovery would read a staged .jsonl as a conversation, and on the same
// filesystem, so that moving a file is a rename. It is removed on every path.
//
// Files and folders are written owner-only (0600 and 0700), whatever mode the
// tar says, and keep the tar's modification times.
func restoreConversation(uuid string, tarStream io.Reader) (conversationRestoredAnswer, error) {
	if err := os.MkdirAll(projectsRoot(), 0o700); err != nil {
		return conversationRestoredAnswer{}, err
	}
	stagingFolder, err := os.MkdirTemp(claudeConfigDir(), ".llm-bridge-claudecode-restore-")
	if err != nil {
		return conversationRestoredAnswer{}, err
	}
	defer os.RemoveAll(stagingFolder)

	projectFolderName, transcript, folderFiles, err := stageConversationTar(uuid, tarStream, stagingFolder)
	if err != nil {
		return conversationRestoredAnswer{}, err
	}

	projectFolder := filepath.Join(projectsRoot(), projectFolderName)
	for _, file := range folderFiles {
		destination := filepath.Join(projectFolder, filepath.FromSlash(file.pathInsideProjectFolder))
		if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
			return conversationRestoredAnswer{}, err
		}
		// A folder file may already be there from a restore that stopped
		// before its transcript; rename replaces it.
		if err := os.Rename(file.stagedPath, destination); err != nil {
			return conversationRestoredAnswer{}, err
		}
	}
	if err := os.MkdirAll(projectFolder, 0o700); err != nil {
		return conversationRestoredAnswer{}, err
	}
	// The transcript goes in by a hard link, which fails if the file already
	// exists, so a conversation Claude Code started meanwhile is never
	// overwritten. The staged name goes with the staging folder.
	destination := filepath.Join(projectFolder, filepath.FromSlash(transcript.pathInsideProjectFolder))
	if err := os.Link(transcript.stagedPath, destination); err != nil {
		return conversationRestoredAnswer{}, fmt.Errorf("put the transcript in place: %w", err)
	}
	return conversationRestoredAnswer{Outcome: outcomeRestored, RestoredFiles: len(folderFiles) + 1}, nil
}

// stageConversationTar reads every entry of the tar into stagingFolder,
// checking each against the shape -export-conversation writes:
// <project folder>/<uuid>.jsonl exactly once, and any number of
// <that project folder>/<uuid>/<relative path>, all regular files.
func stageConversationTar(uuid string, tarStream io.Reader, stagingFolder string) (projectFolderName string, transcript stagedConversationFile, folderFiles []stagedConversationFile, err error) {
	reader := tar.NewReader(tarStream)
	seenNames := map[string]bool{}
	transcriptFound := false
	for entryNumber := 0; ; entryNumber++ {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", stagedConversationFile{}, nil, fmt.Errorf("read tar: %w", err)
		}
		if header.Typeflag != tar.TypeReg {
			return "", stagedConversationFile{}, nil, fmt.Errorf("tar entry %q is not a regular file (type %q)", header.Name, header.Typeflag)
		}
		if seenNames[header.Name] {
			return "", stagedConversationFile{}, nil, fmt.Errorf("tar entry %q appears twice", header.Name)
		}
		seenNames[header.Name] = true
		entryFolder, pathInsideProjectFolder, isTranscript, err := checkConversationTarName(uuid, header.Name)
		if err != nil {
			return "", stagedConversationFile{}, nil, err
		}
		if projectFolderName == "" {
			projectFolderName = entryFolder
		}
		if entryFolder != projectFolderName {
			return "", stagedConversationFile{}, nil, fmt.Errorf("tar entry %q is in project folder %q, but an earlier entry is in %q", header.Name, entryFolder, projectFolderName)
		}

		stagedPath := filepath.Join(stagingFolder, fmt.Sprintf("%06d", entryNumber))
		if err := writeStagedFile(stagedPath, reader, header.ModTime); err != nil {
			return "", stagedConversationFile{}, nil, fmt.Errorf("stage tar entry %q: %w", header.Name, err)
		}
		staged := stagedConversationFile{stagedPath: stagedPath, pathInsideProjectFolder: pathInsideProjectFolder}
		if isTranscript {
			transcriptFound = true
			transcript = staged
			continue
		}
		folderFiles = append(folderFiles, staged)
	}
	if !transcriptFound {
		return "", stagedConversationFile{}, nil, fmt.Errorf("the tar holds no %s.jsonl", uuid)
	}
	return projectFolderName, transcript, folderFiles, nil
}

// checkConversationTarName accepts "<folder>/<uuid>.jsonl" and
// "<folder>/<uuid>/<relative path>", where folder is one plain name and the
// relative path climbs nowhere.
func checkConversationTarName(uuid, name string) (projectFolderName, pathInsideProjectFolder string, isTranscript bool, err error) {
	refuse := func(reason string) (string, string, bool, error) {
		return "", "", false, fmt.Errorf("tar entry %q refused: %s", name, reason)
	}
	if name == "" || strings.HasPrefix(name, "/") {
		return refuse("not a relative path")
	}
	if path.Clean(name) != name {
		return refuse("not a clean path")
	}
	parts := strings.Split(name, "/")
	for _, part := range parts {
		if part == ".." || part == "." || part == "" {
			return refuse("it has a . or .. part")
		}
	}
	if len(parts) < 2 {
		return refuse("not inside a project folder")
	}
	projectFolderName = parts[0]
	if len(parts) == 2 && parts[1] == uuid+".jsonl" {
		return projectFolderName, parts[1], true, nil
	}
	if len(parts) >= 3 && parts[1] == uuid {
		return projectFolderName, strings.Join(parts[1:], "/"), false, nil
	}
	return refuse("not " + uuid + ".jsonl or a file under " + uuid + "/")
}

// writeStagedFile copies one tar entry to a new owner-only file and sets its
// modification time.
func writeStagedFile(stagedPath string, content io.Reader, modificationTime time.Time) error {
	file, err := os.OpenFile(stagedPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(file, content); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	// A zero access time leaves it unchanged; the tar carries only the
	// modification time.
	return os.Chtimes(stagedPath, time.Time{}, modificationTime)
}
