package main

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
)

// promptFiles are the system prompts one Claude Code process reads at its
// start, each in a file only this user can read.
//
// A prompt goes in a file and not in an argument for two reasons. Linux
// refuses to start a program with any one argument over 131,072 bytes, and a
// session's appended prompt, which holds what the person wrote in a project's
// other chats, came to 106,345 bytes on 2027-01-01. And any user of the
// machine can read a running program's arguments.
type promptFiles struct {
	folder    string
	arguments []string
}

// writePromptFiles writes the prompts that are not empty, and answers the
// arguments that name them. The caller removes the files when Claude Code has
// exited.
func writePromptFiles(systemPrompt, appendSystemPrompt string) (promptFiles, error) {
	if systemPrompt == "" && appendSystemPrompt == "" {
		return promptFiles{}, nil
	}
	folder, err := os.MkdirTemp("", "llm-bridge-claudecode-prompt-")
	if err != nil {
		return promptFiles{}, fmt.Errorf("make a folder for the system prompt: %w", err)
	}
	files := promptFiles{folder: folder}
	for _, prompt := range []struct{ flag, fileName, text string }{
		{"--system-prompt-file", "system-prompt.md", systemPrompt},
		{"--append-system-prompt-file", "append-system-prompt.md", appendSystemPrompt},
	} {
		if prompt.text == "" {
			continue
		}
		path := filepath.Join(folder, prompt.fileName)
		if err := os.WriteFile(path, []byte(prompt.text), 0o600); err != nil {
			files.remove()
			return promptFiles{}, fmt.Errorf("write the system prompt: %w", err)
		}
		files.arguments = append(files.arguments, prompt.flag, path)
	}
	return files, nil
}

// remove deletes the files. It does nothing when there are none.
func (files promptFiles) remove() {
	if files.folder == "" {
		return
	}
	if err := os.RemoveAll(files.folder); err != nil {
		log.Printf("[harness] the system prompt's files stay in %s: %v", files.folder, err)
	}
}
