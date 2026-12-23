package tools

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/lokalhub/kloo/internal/edit"
)

// editRecoverEnabled reports whether edit-on-missing-file recovery is on (opt-in,
// KLOO_EDIT_RECOVER=1). A weak model frequently reaches for edit_file to CREATE a
// new file, which fails with a bare "no such file" OS error and sends the model
// thrashing. When on, that error is replaced with a targeted corrective pointing
// at write_file — a one-turn recovery. Off ⇒ stock behavior.
func editRecoverEnabled() bool {
	v := os.Getenv("KLOO_EDIT_RECOVER")
	return v != "" && v != "0"
}

// Tool name constants — the exact snake_case strings from naming.md that Phase
// 02's registry surfaces to the model.
const (
	NameReadFile  = "read_file"
	NameListDir   = "list_dir"
	NameWriteFile = "write_file"
	NameEditFile  = "edit_file"
)

// writeFilePerm is the mode for files written by write_file (matches the edit
// engine's 0644).
const writeFilePerm = 0o644

// maxReadFileBytes caps read_file: a file larger than this is refused (with a
// helpful error) instead of read whole into memory, so the model can't OOM the
// process by reading a multi-GB file (a binary, a model weight, a huge log). It is
// generous for real source; for larger files the model should head/grep via
// run_command.
const maxReadFileBytes = 5 << 20 // 5 MiB

// DirEntry is one entry returned by list_dir: its name and whether it is a
// directory. No filtering is applied here (repo-map ignores are Phase 03).
type DirEntry struct {
	Name  string
	IsDir bool
}

// ReadFile is the read_file tool: it returns the content of relPath, resolved
// through the workspace jail. A missing file yields a clear error matching
// os.ErrNotExist that names the path — never a panic or a silent empty string.
func ReadFile(ws Workspace, relPath string) (string, error) {
	abs, err := ws.ResolveRead(relPath)
	if err != nil {
		return "", err
	}
	if info, err := os.Stat(abs); err == nil && info.Size() > maxReadFileBytes {
		return "", fmt.Errorf("tools: read_file %s: file is %d bytes (cap %d) — too large to read whole; use run_command with head/sed/grep to inspect it", relPath, info.Size(), maxReadFileBytes)
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return "", fmt.Errorf("tools: read_file %s: %w", relPath, err)
	}
	return string(data), nil
}

// ListDir is the list_dir tool: it lists the entries of the directory at
// relPath, resolved through the jail. It filters nothing — dotfiles and
// .gitignore still appear. A missing or non-directory path yields a clear error.
func ListDir(ws Workspace, relPath string) ([]DirEntry, error) {
	abs, err := ws.ResolveRead(relPath)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(abs)
	if err != nil {
		return nil, fmt.Errorf("tools: list_dir %s: %w", relPath, err)
	}
	out := make([]DirEntry, 0, len(entries))
	for _, e := range entries {
		out = append(out, DirEntry{Name: e.Name(), IsDir: e.IsDir()})
	}
	return out, nil
}

// WriteFile is the write_file tool: it writes content to relPath (resolved
// through the jail), creating parent directories as needed.
//
// Overwrite rule (decisions.md): write_file MAY overwrite an existing file —
// full-content replacement is its purpose. This contrasts with edit.CreateFile
// (the empty-SEARCH new-file form), which refuses to clobber. The model's
// preferred in-place edit channel is edit_file (SEARCH/REPLACE), not write_file.
func WriteFile(ws Workspace, relPath, content string) error {
	abs, err := ws.ResolveWrite(relPath)
	if err != nil {
		return err
	}
	// Scope gate (A1/A2): reject a denied/read-only/outside-allow target BEFORE any
	// disk side effect (no MkdirAll, no WriteFile), so the file bytes are unchanged.
	if serr := ws.checkWrite(abs, NameWriteFile); serr != nil {
		return serr
	}
	if dir := filepath.Dir(abs); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("tools: write_file mkdir for %s: %w", relPath, err)
		}
	}
	if err := os.WriteFile(abs, []byte(content), writeFilePerm); err != nil {
		return fmt.Errorf("tools: write_file %s: %w", relPath, err)
	}
	return nil
}

// EditFile is the edit_file tool: the model's primary, preferred edit channel.
// It parses blockText with the Phase-01 edit engine (edit.Parse) and applies the
// blocks to relPath (resolved through the jail) via edit.Apply — it does NOT
// re-implement parsing or matching.
//
// edit_file is a single-file tool: every block in blockText is applied to
// relPath (the block's own filename line is informational; decisions.md). The
// engine's failure modes are surfaced unchanged so errors.Is still matches:
// a malformed block → edit.ErrMalformedBlock (nothing written); a SEARCH that is
// absent → edit.ErrSearchNotFound (file byte-unchanged, no fuzzy fallback).
func EditFile(ws Workspace, relPath, blockText string) error {
	abs, err := ws.ResolveWrite(relPath)
	if err != nil {
		return err
	}
	// Scope gate (A1/A2): reject a denied/read-only/outside-allow target BEFORE the
	// edit engine parses or applies anything, so the file is left byte-identical.
	if serr := ws.checkWrite(abs, NameEditFile); serr != nil {
		return serr
	}
	// ParseFlexible accepts both fenced and BARE (unfenced) blocks — small models
	// often drop the ``` fence, and strict Parse would then find nothing.
	blocks, err := edit.ParseFlexible(blockText)
	if err != nil {
		return fmt.Errorf("tools: edit_file %s: %w", relPath, err)
	}
	// Never silently succeed on a no-op: if no block parsed, the model's diff was
	// not a SEARCH/REPLACE block. Returning success here let the model believe it
	// edited while the file was untouched — the run then loops re-"editing" forever.
	if len(blocks) == 0 {
		// The error names the shape that ARRIVED and both shapes that work, anchored
		// in this file's own lines — see edit_shape.go for the measured reason a
		// generic restatement of the grammar is worse than no answer at all.
		return noBlockError(relPath, abs)
	}
	// Single-file tool: retarget every parsed block to the resolved path.
	for i := range blocks {
		blocks[i].File = abs
	}
	if _, err := edit.Apply(blocks); err != nil {
		// #E edit-on-missing-file recovery (KLOO_EDIT_RECOVER): edit_file only
		// modifies EXISTING files; a model that used it to CREATE a file gets a bare
		// "no such file" error and thrashes. Replace it with a targeted corrective
		// so the model switches to write_file in one turn.
		if editRecoverEnabled() && errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("tools: edit_file %s: file does not exist yet — edit_file only modifies EXISTING files. Use write_file to CREATE a new file with its full content: %w", relPath, err)
		}
		return fmt.Errorf("tools: edit_file %s: %w", relPath, err)
	}
	return nil
}
