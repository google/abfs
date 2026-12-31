// Copyright 2026 Google LLC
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

package server

import (
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
)

func dateTimePrefix() []byte {
	return []byte(time.Now().Format(time.DateTime) + " ")
}

// ResilientPrinter writes a file at a configured path and will re-create the
// file when it is unlinked.
type ResilientPrinter struct {
	path    string
	fileMu  sync.RWMutex
	file    *os.File
	watcher *fsnotify.Watcher

	// signal exit to the watch goroutine
	exit chan struct{}
	wg   sync.WaitGroup

	closeOnce sync.Once
	closeErr  error
}

func NewResilientPrinter(path string) (*ResilientPrinter, error) {
	r := &ResilientPrinter{
		path: path,
		exit: make(chan struct{}),
	}

	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	r.watcher = watcher

	err = r.createFile()
	if err != nil {
		_ = r.Close()
		return nil, err
	}

	if err := r.watcher.Add(r.path); err != nil {
		_ = r.Close()
		return nil, err
	}

	r.wg.Add(1)
	go r.watchFile()

	return r, nil
}

// Update the existing file pointer before closing the previous file.
// Writers holding fileMu.RLock either finish writing to the old file or see
// the new file, never a closed fd.
func (r *ResilientPrinter) createFile() error {
	f, err := os.OpenFile(r.path, os.O_CREATE|os.O_APPEND|os.O_RDWR, 0644)
	if err != nil {
		return err
	}

	r.fileMu.Lock()
	prevFile := r.file
	r.file = f
	r.fileMu.Unlock()

	if prevFile != nil {
		if err := prevFile.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			log.Printf("ResilientPrinter: failed to close previous log file %s: %v\n", r.path, err)
		}
	}

	return nil
}

func (r *ResilientPrinter) Close() error {
	r.closeOnce.Do(func() {
		// Signal for the watch goroutine to exit
		if r.exit != nil {
			close(r.exit)
		}
		var err error
		if r.watcher != nil {
			err = r.watcher.Close()
		}
		// Wait for the watch goroutine to exit before closing r.file so createFile cannot race.
		r.wg.Wait()
		r.watcher = nil

		r.fileMu.Lock()
		f := r.file
		r.file = nil
		r.fileMu.Unlock()
		if f != nil {
			err = errors.Join(err, f.Close())
		}
		r.closeErr = err
	})
	return r.closeErr
}

func (r *ResilientPrinter) watchFile() {
	defer r.wg.Done()

	for {
		select {
		case <-r.exit:
			return
		case event, ok := <-r.watcher.Events:
			if !ok {
				return
			}

			if event.Has(fsnotify.Remove) || event.Has(fsnotify.Chmod) || event.Has(fsnotify.Rename) {
				for _, statErr := os.Stat(r.path); errors.Is(statErr, fs.ErrNotExist); _, statErr = os.Stat(r.path) {
					select {
					case <-r.exit:
						return
					default:
					}

					if err := r.createFile(); err != nil {
						log.Printf("ResilientPrinter: Unable to recreate log file %s: %v\n", r.path, err)
						return
					}

					_ = r.watcher.Remove(r.path)
					if err := r.watcher.Add(r.path); err != nil {
						if errors.Is(err, fs.ErrNotExist) {
							continue
						}
						log.Printf("ResilientPrinter: Cannot add watch for %s: %v\n", r.path, err)
						return
					}
					break
				}
			}
		case _, ok := <-r.watcher.Errors:
			if !ok {
				return
			}
		}
	}
}

func (r *ResilientPrinter) writeMsg(msg string) {
	r.fileMu.RLock()
	defer r.fileMu.RUnlock()
	if r.file == nil {
		log.Printf("Failed to print log: %s: printer closed", msg)
		return
	}
	if _, err := fmt.Fprint(r.file, msg); err != nil {
		log.Printf("Failed to print log: %s: %v", msg, err)
	}
}

func (r *ResilientPrinter) Printf(format string, a ...any) {
	msg := string(fmt.Appendf(dateTimePrefix(), format, a...))
	r.writeMsg(msg)
}

func (r *ResilientPrinter) Println(a ...any) {
	msg := string(fmt.Appendln(dateTimePrefix(), a...))
	r.writeMsg(msg)
}

func (r *ResilientPrinter) Fatalf(format string, a ...any) {
	msg := string(fmt.Appendf(dateTimePrefix(), format, a...))
	r.writeMsg(msg)
	os.Exit(1)
}

func (r *ResilientPrinter) Fatal(a ...any) {
	msg := string(fmt.Append(dateTimePrefix(), a...))
	r.writeMsg(msg)
	os.Exit(1)
}

type DefaultPrinter struct {
}

func (d *DefaultPrinter) Printf(format string, a ...any) {
	fmt.Print(string(fmt.Appendf(dateTimePrefix(), format, a...)))
}

func (d *DefaultPrinter) Println(a ...any) {
	fmt.Print(string(fmt.Appendln(dateTimePrefix(), a...)))
}

func (d *DefaultPrinter) Fatalf(format string, a ...any) {
	fmt.Print(string(fmt.Appendf(dateTimePrefix(), format, a...)))
	os.Exit(1)
}

func (d *DefaultPrinter) Fatal(a ...any) {
	fmt.Print(string(fmt.Append(dateTimePrefix(), a...)))
	os.Exit(1)
}

func (d *DefaultPrinter) Close() error {
	return nil
}

func PrinterOrDefault(printer Printer) Printer {
	if printer == nil {
		return &DefaultPrinter{}
	}

	return printer
}
