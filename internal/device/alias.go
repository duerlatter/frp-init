package device

import (
	"bytes"
	"fmt"
	"os"
	"strings"
)

const (
	aliasFile  = "/etc/profile.d/frp-init-aliases.sh"
	aliasText  = "alias ll='ls -l --color=auto'\n"
	aliasBegin = "# BEGIN frp-init ll alias"
	aliasEnd   = "# END frp-init ll alias"
	// The leading newline belongs to the managed block, so removal restores
	// the original file even when it had no final newline.
	aliasBlock = "\n" + aliasBegin + "\n" +
		"case $- in\n" +
		"  *i*) [ -r /etc/profile.d/frp-init-aliases.sh ] && . /etc/profile.d/frp-init-aliases.sh ;;\n" +
		"esac\n" +
		aliasEnd + "\n"
)

var aliasStartupFiles = [...]string{"/etc/profile", "/etc/bash.bashrc"}

type startupChange struct {
	path string
	info os.FileInfo
	old  []byte
	next []byte
}

// ensureGlobalAlias wires the dedicated file into both Bash startup paths.
// Existing completed installations call this too, so rerunning firstrun repairs
// an alias that was not loaded by their original image.
func (r *Runner) ensureGlobalAlias() error {
	changes, err := r.planAliasStartupChanges(true)
	if err != nil {
		return err
	}
	if err := r.write(aliasFile, []byte(aliasText), 0644); err != nil {
		return fmt.Errorf("write global alias: %w", err)
	}
	return r.applyAliasStartupChanges(changes)
}

// removeGlobalAliasHooks changes only exact blocks owned by frp-init. A
// modified or partial block is left for an operator rather than deleting it.
func (r *Runner) removeGlobalAliasHooks() error {
	changes, err := r.planAliasStartupChanges(false)
	if err != nil {
		return err
	}
	return r.applyAliasStartupChanges(changes)
}

func (r *Runner) planAliasStartupChanges(install bool) ([]startupChange, error) {
	changes := make([]startupChange, 0, len(aliasStartupFiles))
	for _, path := range aliasStartupFiles {
		actual := r.path(path)
		info, err := os.Lstat(actual)
		if err != nil {
			if !install && genuinelyMissing(err) {
				continue
			}
			return nil, fmt.Errorf("inspect shell startup file %s: %w", path, err)
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("shell startup file %s is not a regular file", path)
		}
		old, err := os.ReadFile(actual)
		if err != nil {
			return nil, fmt.Errorf("read shell startup file %s: %w", path, err)
		}
		body := string(old)
		beginCount, endCount := strings.Count(body, aliasBegin), strings.Count(body, aliasEnd)
		if beginCount > 1 || endCount > 1 || beginCount != endCount ||
			(beginCount == 1 && strings.Count(body, aliasBlock) != 1) {
			return nil, fmt.Errorf("shell startup file %s has a malformed frp-init alias block", path)
		}
		next := old
		if install && beginCount == 0 {
			next = append(append([]byte(nil), old...), []byte(aliasBlock)...)
		} else if !install && beginCount == 1 {
			next = []byte(strings.Replace(body, aliasBlock, "", 1))
		}
		changes = append(changes, startupChange{path: path, info: info, old: old, next: next})
	}
	return changes, nil
}

func (r *Runner) applyAliasStartupChanges(changes []startupChange) error {
	for _, change := range changes {
		if bytes.Equal(change.old, change.next) {
			continue
		}
		mode := change.info.Mode() & (os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky)
		rename := os.Rename
		if r.RenameFile != nil {
			rename = r.RenameFile
		}
		if err := writeAtomicWithRename(r.path(change.path), change.next, mode, func(from, to string) error {
			if ownerErr := preserveStartupOwner(from, change.info); ownerErr != nil {
				return ownerErr
			}
			// chown may clear setuid/setgid bits; restore the original mode
			// before the new file becomes visible to shell sessions.
			if modeErr := os.Chmod(from, mode); modeErr != nil {
				return modeErr
			}
			return rename(from, to)
		}); err != nil {
			return fmt.Errorf("update shell startup file %s: %w", change.path, err)
		}
	}
	return nil
}
