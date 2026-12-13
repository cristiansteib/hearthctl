package config

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/fsnotify/fsnotify"
)

const watchDebounce = 500 * time.Millisecond

// Watch calls onChange (debounced 500ms) whenever the file at path is
// created, written, renamed or removed. It watches the parent directory, so
// editor rename-replace and late file creation are seen. It blocks until ctx
// is done (returns nil) or the watcher fails (returns the error).
func Watch(ctx context.Context, path string, onChange func()) error {
	return watch(ctx, path, watchDebounce, onChange)
}

func watch(ctx context.Context, path string, debounce time.Duration, onChange func()) error {
	path = filepath.Clean(path)
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return fmt.Errorf("config watch: %w", err)
	}
	defer w.Close()
	if err := w.Add(filepath.Dir(path)); err != nil {
		return fmt.Errorf("config watch %s: %w", filepath.Dir(path), err)
	}

	timer := time.NewTimer(debounce)
	timer.Stop()
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case ev, ok := <-w.Events:
			if !ok {
				return fmt.Errorf("config watch: event channel closed")
			}
			if filepath.Clean(ev.Name) != path || ev.Op == fsnotify.Chmod {
				continue
			}
			timer.Reset(debounce)
		case err, ok := <-w.Errors:
			if !ok {
				return fmt.Errorf("config watch: error channel closed")
			}
			if errors.Is(err, fsnotify.ErrEventOverflow) {
				timer.Reset(debounce) // events lost: re-read to be safe
				continue
			}
			return fmt.Errorf("config watch: %w", err)
		case <-timer.C:
			onChange()
		}
	}
}
