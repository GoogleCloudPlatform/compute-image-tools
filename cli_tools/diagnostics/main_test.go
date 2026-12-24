//  Copyright 2026 Google LLC
//
//  Licensed under the Apache License, Version 2.0 (the "License");
//  you may not use this file except in compliance with the License.
//  You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
//  Unless required by applicable law or agreed to in writing, software
//  distributed under the License is distributed on an "AS IS" BASIS,
//  WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
//  See the License for the specific language governing permissions and
//  limitations under the License.

package main

import (
	"archive/zip"
	"os"
	"path/filepath"
	"testing"
)

func TestZipFiles(t *testing.T) {
	dir := t.TempDir()
	f1 := filepath.Join(dir, "a.log")
	if err := os.WriteFile(f1, []byte("hello"), 0644); err != nil {
		t.Fatal(err)
	}

	outZip := filepath.Join(dir, "out.zip")
	if err := zipFiles([]logFolder{{name: "System", files: []string{f1}}}, outZip); err != nil {
		t.Fatalf("zipFiles() error: %v", err)
	}
	if err := zipFiles([]logFolder{{name: "System", files: []string{filepath.Join(dir, "missing.log"), f1}}}, outZip); err != errNonFatal {
		t.Fatalf("zipFiles() with missing file = %v; want %v", err, errNonFatal)
	}

	r, err := zip.OpenReader(outZip)
	if err != nil {
		t.Fatalf("zip.OpenReader() error: %v", err)
	}
	defer r.Close()
	if len(r.File) != 1 || r.File[0].Name != "System/a.log" {
		t.Errorf("zip entries = %v; want [System/a.log]", r.File)
	}
}
