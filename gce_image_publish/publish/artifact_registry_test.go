//  Copyright 2026 Google Inc. All Rights Reserved.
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

package publish

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	// allowlist:crypto/md5

	"cloud.google.com/go/storage"
	daisy "github.com/GoogleCloudPlatform/compute-daisy"
	"github.com/google/go-cmp/cmp"
	"google.golang.org/api/artifactregistry/v1"
	computeAlpha "google.golang.org/api/compute/v0.alpha"
	"google.golang.org/api/option"
)

const (
	testArtifactRegistryRepo = "projects/p/locations/us/repositories/gce-images"
	testGeneration           = 7
)

var (
	testTarball       = []byte("fake image tarball")
	testTarballMD5    = md5.Sum(testTarball)
	testTarballSHA256 = sha256.Sum256(testTarball)
	testUpload        = tarballUpload{
		repository: testArtifactRegistryRepo,
		packageID:  "foo-family",
		versionID:  "v1",
		filename:   "foo-v1.tar.gz",
		gcsPath:    "gs://bucket/foo-v1.tar.gz",
	}
)

// fakeGCS serves testTarball as gs://bucket/foo-v1.tar.gz at testGeneration,
// with the given MD5.
type fakeGCS struct {
	objectMD5 []byte
}

func (fake *fakeGCS) objectAttrs(_ context.Context, bucket, object string) (*storage.ObjectAttrs, error) {
	return &storage.ObjectAttrs{Bucket: bucket, Name: object, Size: int64(len(testTarball)), MD5: fake.objectMD5, Generation: testGeneration}, nil
}

func (fake *fakeGCS) newReader(_ context.Context, bucket, object string, generation int64) (io.ReadCloser, error) {
	if bucket != "bucket" || object != "foo-v1.tar.gz" || generation != testGeneration {
		return nil, fmt.Errorf("read gs://%s/%s generation %d, want gs://bucket/foo-v1.tar.gz generation %d", bucket, object, generation, testGeneration)
	}
	return io.NopCloser(bytes.NewReader(testTarball)), nil
}

// fakeArtifactRegistry returns existingFiles for every version and records uploads.
type fakeArtifactRegistry struct {
	existingFiles []*artifactregistry.GoogleDevtoolsArtifactregistryV1File
	uploadErr     error
	uploaded      []tarballUpload
}

func (fake *fakeArtifactRegistry) listFiles(context.Context, tarballUpload) ([]*artifactregistry.GoogleDevtoolsArtifactregistryV1File, error) {
	return fake.existingFiles, nil
}

func (fake *fakeArtifactRegistry) upload(_ context.Context, upload tarballUpload, tarball io.Reader) error {
	if fake.uploadErr != nil {
		return fake.uploadErr
	}
	if uploadedData, _ := io.ReadAll(tarball); !bytes.Equal(uploadedData, testTarball) {
		return errors.New("uploaded unexpected data")
	}
	fake.uploaded = append(fake.uploaded, upload)
	return nil
}

// existingFile returns an Artifact Registry file of the given size with one
// hash of the given type.
func existingFile(size int, hashType string, hash []byte) *artifactregistry.GoogleDevtoolsArtifactregistryV1File {
	return &artifactregistry.GoogleDevtoolsArtifactregistryV1File{
		SizeBytes: int64(size),
		Hashes:    []*artifactregistry.Hash{{Type: hashType, Value: base64.StdEncoding.EncodeToString(hash)}},
	}
}

func TestUploadTarball(t *testing.T) {
	size := len(testTarball)
	otherMD5 := md5.Sum([]byte("other"))
	otherSHA256 := sha256.Sum256([]byte("other"))
	sameFile := existingFile(size, "MD5", testTarballMD5[:])
	tests := []struct {
		desc          string
		gcsMD5        []byte
		existingFiles []*artifactregistry.GoogleDevtoolsArtifactregistryV1File
		uploadErr     error
		wantUploaded  bool
		wantErr       bool
	}{
		{desc: "new version is uploaded", gcsMD5: testTarballMD5[:], wantUploaded: true},
		{desc: "same tarball is skipped", gcsMD5: testTarballMD5[:], existingFiles: []*artifactregistry.GoogleDevtoolsArtifactregistryV1File{sameFile}},
		{desc: "different tarball fails", gcsMD5: testTarballMD5[:], existingFiles: []*artifactregistry.GoogleDevtoolsArtifactregistryV1File{existingFile(size, "MD5", otherMD5[:])}, wantErr: true},
		{desc: "same MD5 with different size fails", gcsMD5: testTarballMD5[:], existingFiles: []*artifactregistry.GoogleDevtoolsArtifactregistryV1File{existingFile(size+1, "MD5", testTarballMD5[:])}, wantErr: true},
		{desc: "version with more than one file fails", gcsMD5: testTarballMD5[:], existingFiles: []*artifactregistry.GoogleDevtoolsArtifactregistryV1File{sameFile, sameFile}, wantErr: true},
		{desc: "composite object with same SHA-256 is skipped", existingFiles: []*artifactregistry.GoogleDevtoolsArtifactregistryV1File{existingFile(size, "SHA256", testTarballSHA256[:])}},
		{desc: "composite object with different SHA-256 fails", existingFiles: []*artifactregistry.GoogleDevtoolsArtifactregistryV1File{existingFile(size, "SHA256", otherSHA256[:])}, wantErr: true},
		{desc: "upload error", uploadErr: errors.New("upload failed"), wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.desc, func(t *testing.T) {
			registry := &fakeArtifactRegistry{existingFiles: test.existingFiles, uploadErr: test.uploadErr}
			err := uploadTarball(context.Background(), &fakeGCS{objectMD5: test.gcsMD5}, registry, testUpload)
			if gotErr := err != nil; gotErr != test.wantErr {
				t.Fatalf("uploadTarball() error = %v, wantErr %t", err, test.wantErr)
			}
			if gotUploaded := len(registry.uploaded) == 1; gotUploaded != test.wantUploaded {
				t.Errorf("uploadTarball() uploaded = %v, want uploaded %t", registry.uploaded, test.wantUploaded)
			}
		})
	}
}

func TestUploadToArtifactRegistry(t *testing.T) {
	secondUpload := testUpload
	secondUpload.packageID = "bar-family"
	publishConfig := &Publish{toUpload: []tarballUpload{testUpload, secondUpload}}
	registry := &fakeArtifactRegistry{}
	if err := publishConfig.uploadToArtifactRegistry(context.Background(), &fakeGCS{}, registry); err != nil {
		t.Fatalf("uploadToArtifactRegistry() got unexpected error: %v", err)
	}
	if diff := cmp.Diff(publishConfig.toUpload, registry.uploaded, cmp.AllowUnexported(tarballUpload{})); diff != "" {
		t.Errorf("uploadToArtifactRegistry() uploads mismatch (-want +got):\n%s", diff)
	}
}

func TestUploadToArtifactRegistryNothingToUpload(t *testing.T) {
	// Returns before creating clients, so no credentials are needed.
	if err := (&Publish{}).UploadToArtifactRegistry(context.Background()); err != nil {
		t.Errorf("UploadToArtifactRegistry() got unexpected error: %v", err)
	}
}

func TestUploadToArtifactRegistryUsesClientOptions(t *testing.T) {
	var requested atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requested.Store(true)
		http.NotFound(writer, request)
	}))
	defer server.Close()
	publishConfig := &Publish{toUpload: []tarballUpload{testUpload}}
	err := publishConfig.UploadToArtifactRegistry(context.Background(), option.WithEndpoint(server.URL+"/"), option.WithHTTPClient(server.Client()))
	if err == nil || !requested.Load() {
		t.Errorf("UploadToArtifactRegistry() = %v, requested = %t; want the test server's not found error", err, requested.Load())
	}
}

// newTestRegistry returns a serviceArtifactRegistryClient that sends its
// requests to handler.
func newTestRegistry(t *testing.T, handler http.HandlerFunc) *serviceArtifactRegistryClient {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	service, err := artifactregistry.NewService(context.Background(), option.WithEndpoint(server.URL+"/"), option.WithHTTPClient(server.Client()))
	if err != nil {
		t.Fatalf("artifactregistry.NewService() got unexpected error: %v", err)
	}
	return &serviceArtifactRegistryClient{service}
}

// skipWaits removes the waits between polls and retries until the test ends.
func skipWaits(t *testing.T) {
	savedPollInterval, savedRetryDelay := uploadPollInterval, retryDelay
	uploadPollInterval, retryDelay = 0, 0
	t.Cleanup(func() { uploadPollInterval, retryDelay = savedPollInterval, savedRetryDelay })
}

func writeJSON(t *testing.T, writer http.ResponseWriter, value any) {
	if err := json.NewEncoder(writer).Encode(value); err != nil {
		t.Errorf("writing test server response: %v", err)
	}
}

func TestServiceListFiles(t *testing.T) {
	skipWaits(t)
	wantPath := "/v1/" + testArtifactRegistryRepo + "/files"
	wantFilter := fmt.Sprintf("owner=%q", testUpload.versionName())
	var requests atomic.Int32
	registry := newTestRegistry(t, func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != wantPath || request.URL.Query().Get("filter") != wantFilter {
			t.Errorf("got request %s, want path %s with filter %s", request.URL, wantPath, wantFilter)
		}
		switch {
		case requests.Add(1) == 1:
			// A transient error is retried.
			writer.WriteHeader(http.StatusServiceUnavailable)
		case request.URL.Query().Get("pageToken") == "":
			writeJSON(t, writer, &artifactregistry.ListFilesResponse{
				Files:         []*artifactregistry.GoogleDevtoolsArtifactregistryV1File{{Name: "first"}},
				NextPageToken: "second-page",
			})
		default:
			writeJSON(t, writer, &artifactregistry.ListFilesResponse{
				Files: []*artifactregistry.GoogleDevtoolsArtifactregistryV1File{{Name: "second"}},
			})
		}
	})
	files, err := registry.listFiles(context.Background(), testUpload)
	if err != nil {
		t.Fatalf("listFiles() got unexpected error: %v", err)
	}
	var fileNames []string
	for _, file := range files {
		fileNames = append(fileNames, file.Name)
	}
	if diff := cmp.Diff([]string{"first", "second"}, fileNames); diff != "" {
		t.Errorf("listFiles() file names mismatch (-want +got):\n%s", diff)
	}
}

func TestServiceUpload(t *testing.T) {
	skipWaits(t)
	const operationName = "projects/p/locations/us/operations/upload"
	tests := []struct {
		desc           string
		operationError *artifactregistry.Status
		wantErr        bool
	}{
		{desc: "operation succeeds"},
		{desc: "operation fails", operationError: &artifactregistry.Status{Message: "bad tarball"}, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.desc, func(t *testing.T) {
			var uploadedTarball atomic.Bool
			var operationGets atomic.Int32
			registry := newTestRegistry(t, func(writer http.ResponseWriter, request *http.Request) {
				switch request.URL.Path {
				case "/upload/v1/" + testArtifactRegistryRepo + "/genericArtifacts:create":
					body, _ := io.ReadAll(request.Body)
					uploadedTarball.Store(bytes.Contains(body, testTarball))
					writeJSON(t, writer, &artifactregistry.UploadGenericArtifactMediaResponse{Operation: &artifactregistry.Operation{Name: operationName}})
				case "/v1/" + operationName:
					switch operationGets.Add(1) {
					case 1:
						// A transient error is retried.
						writer.WriteHeader(http.StatusServiceUnavailable)
					case 2:
						writeJSON(t, writer, &artifactregistry.Operation{Name: operationName})
					default:
						writeJSON(t, writer, &artifactregistry.Operation{Name: operationName, Done: true, Error: test.operationError})
					}
				default:
					t.Errorf("got unexpected request %s %s", request.Method, request.URL)
					http.NotFound(writer, request)
				}
			})
			err := registry.upload(context.Background(), testUpload, bytes.NewReader(testTarball))
			if gotErr := err != nil; gotErr != test.wantErr {
				t.Errorf("upload() error = %v, wantErr %t", err, test.wantErr)
			}
			if !uploadedTarball.Load() {
				t.Error("upload() didn't send the tarball")
			}
		})
	}
}

func TestNewTarballUploadRejectsInvalidIDs(t *testing.T) {
	tests := []struct {
		desc           string
		family         string
		publishVersion string
	}{
		{desc: "empty family", family: "", publishVersion: "v1"},
		{desc: "family with a slash", family: "foo/family", publishVersion: "v1"},
		{desc: "empty publish version", family: "foo-family", publishVersion: ""},
		{desc: "uppercase publish version", family: "foo-family", publishVersion: "V1"},
		{desc: "publish version latest", family: "foo-family", publishVersion: "latest"},
	}
	for _, test := range tests {
		t.Run(test.desc, func(t *testing.T) {
			publishConfig := &Publish{ArtifactRegistryRepo: testArtifactRegistryRepo, publishVersion: test.publishVersion}
			if _, err := publishConfig.newTarballUpload(&Image{Prefix: "foo", Family: test.family}, false); err == nil {
				t.Errorf("newTarballUpload() with family %q and publish version %q got nil error, want error", test.family, test.publishVersion)
			}
		})
	}
}

func TestPopulateWorkflowRecordsUploads(t *testing.T) {
	wantUpload := tarballUpload{
		repository: testArtifactRegistryRepo,
		packageID:  "foo-family",
		versionID:  "pv",
		filename:   "foo-pv.tar.gz",
		gcsPath:    "gs://bucket/path/foo-sv/root.tar.gz",
	}
	noRootUpload := wantUpload
	noRootUpload.gcsPath = "gs://bucket/path/foo-sv.tar.gz"
	tests := []struct {
		desc             string
		gcsPath          string
		alreadyPublished bool
		rollback         bool
		skipDuplicates   bool
		noRoot           bool
		want             []tarballUpload
	}{
		{desc: "Artifact Registry with GCS source", gcsPath: "gs://bucket/path", want: []tarballUpload{wantUpload}},
		{desc: "trailing slash in GCS path", gcsPath: "gs://bucket/path/", want: []tarballUpload{wantUpload}},
		{desc: "noRoot", gcsPath: "gs://bucket/path", noRoot: true, want: []tarballUpload{noRootUpload}},
		{desc: "no GCS source"},
		{desc: "rollback", gcsPath: "gs://bucket/path", alreadyPublished: true, rollback: true},
		{desc: "skipDuplicates with the image already published", gcsPath: "gs://bucket/path", alreadyPublished: true, skipDuplicates: true},
	}
	for _, test := range tests {
		t.Run(test.desc, func(t *testing.T) {
			publishConfig := &Publish{ArtifactRegistryRepo: testArtifactRegistryRepo, SourceGCSPath: test.gcsPath, PublishProject: "foo-project", sourceVersion: "sv", publishVersion: "pv"}
			image := &Image{Prefix: "foo", Family: "foo-family", RolloutPolicy: &computeAlpha.RolloutPolicy{}}
			var publishedImages []*computeAlpha.Image
			if test.alreadyPublished {
				publishedImages = []*computeAlpha.Image{{Name: "foo-pv", Family: "foo-family"}}
			}
			if err := publishConfig.populateWorkflow(context.Background(), daisy.New(), publishedImages, image, test.rollback, test.skipDuplicates, false, test.noRoot, false); err != nil {
				t.Fatalf("populateWorkflow() got unexpected error: %v", err)
			}
			if diff := cmp.Diff(test.want, publishConfig.toUpload, cmp.AllowUnexported(tarballUpload{})); diff != "" {
				t.Errorf("populateWorkflow() toUpload mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

func TestSplitGCSPath(t *testing.T) {
	bucket, object, err := splitGCSPath("gs://bucket/dir/root.tar.gz")
	if err != nil || bucket != "bucket" || object != "dir/root.tar.gz" {
		t.Errorf(`splitGCSPath("gs://bucket/dir/root.tar.gz") = (%q, %q, %v), want ("bucket", "dir/root.tar.gz", nil)`, bucket, object, err)
	}
	for _, badPath := range []string{"gs://bucket", "gs://bucket/", "bucket/object"} {
		if _, _, err := splitGCSPath(badPath); err == nil {
			t.Errorf("splitGCSPath(%q) expected error, got nil", badPath)
		}
	}
}
