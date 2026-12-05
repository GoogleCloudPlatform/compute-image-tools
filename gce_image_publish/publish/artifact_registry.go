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
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"cloud.google.com/go/storage"
	"google.golang.org/api/artifactregistry/v1"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
)

var (
	// artifactRegistryRepoRegex matches projects/<project>/locations/<location>/repositories/<repository>.
	artifactRegistryRepoRegex = regexp.MustCompile(`^projects/[^/]+/locations/[^/]+/repositories/[^/]+$`)
	// packageIDRegex and versionIDRegex match valid Artifact Registry generic
	// package and version IDs.
	packageIDRegex = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9._-]{0,254}[a-zA-Z0-9])?$`)
	versionIDRegex = regexp.MustCompile(`^[a-z0-9]([a-z0-9.+~:-]{0,126}[a-z0-9])?$`)
)

// uploadPollInterval is how often to check whether an upload has finished, and
// retryDelay is how long to wait before the first retry of a transient API
// error. They are variables so tests can shorten them.
var (
	uploadPollInterval = 5 * time.Second
	retryDelay         = time.Second
)

// maxAttempts is how many times an API call is tried before giving up.
const maxAttempts = 5

// tarballUpload describes an image tarball in GCS and the Artifact Registry
// version that the image is published from.
type tarballUpload struct {
	repository string // projects/<project>/locations/<location>/repositories/<repository>
	packageID  string // the image family
	versionID  string // the publish version
	filename   string // <image prefix>-<publish version>.tar.gz
	gcsPath    string // gs://<bucket>/<object> of the tarball to upload
}

// versionName returns the Artifact Registry version resource name, which GCE
// accepts as an image's RawDisk.Source.
func (upload tarballUpload) versionName() string {
	return fmt.Sprintf("%s/packages/%s/versions/%s", upload.repository, upload.packageID, upload.versionID)
}

// newTarballUpload returns where img is published from in ArtifactRegistryRepo.
func (p *Publish) newTarballUpload(img *Image, noRoot bool) (tarballUpload, error) {
	if !packageIDRegex.MatchString(img.Family) {
		return tarballUpload{}, fmt.Errorf("image %q: family %q is not a valid Artifact Registry package ID", img.Prefix, img.Family)
	}
	if !versionIDRegex.MatchString(p.publishVersion) || p.publishVersion == "latest" {
		return tarballUpload{}, fmt.Errorf(`image %q: publish version %q is not a valid Artifact Registry version ID (lowercase letters, numbers and "-.+~:" only, not "latest")`, img.Prefix, p.publishVersion)
	}
	return tarballUpload{
		repository: p.ArtifactRegistryRepo,
		packageID:  img.Family,
		versionID:  p.publishVersion,
		filename:   p.publishName(img) + ".tar.gz",
		gcsPath:    p.gcsSourcePath(p.sourceName(img), noRoot),
	}, nil
}

// gcsReader reads image tarballs from GCS. It is an interface so tests can fake it.
type gcsReader interface {
	objectAttrs(ctx context.Context, bucket, object string) (*storage.ObjectAttrs, error)
	// newReader reads the given generation of the object as stored, without
	// decompressing it.
	newReader(ctx context.Context, bucket, object string, generation int64) (io.ReadCloser, error)
}

// artifactRegistryClient lists and uploads files in an Artifact Registry
// version. It is an interface so tests can fake it.
type artifactRegistryClient interface {
	listFiles(ctx context.Context, upload tarballUpload) ([]*artifactregistry.GoogleDevtoolsArtifactregistryV1File, error)
	upload(ctx context.Context, upload tarballUpload, tarball io.Reader) error
}

// UploadToArtifactRegistry uploads the tarballs of the images that the
// workflows from PublishCreateWorkflows will create from ArtifactRegistryRepo.
func (p *Publish) UploadToArtifactRegistry(ctx context.Context, clientOptions ...option.ClientOption) error {
	if len(p.toUpload) == 0 {
		return nil
	}
	storageClient, err := storage.NewClient(ctx, clientOptions...)
	if err != nil {
		return err
	}
	defer storageClient.Close()
	registryService, err := artifactregistry.NewService(ctx, clientOptions...)
	if err != nil {
		return err
	}
	return p.uploadToArtifactRegistry(ctx, &storageGCSReader{storageClient}, &serviceArtifactRegistryClient{registryService})
}

func (p *Publish) uploadToArtifactRegistry(ctx context.Context, gcs gcsReader, registry artifactRegistryClient) error {
	for _, upload := range p.toUpload {
		fmt.Printf("[%q] Uploading %s to %s\n", p.Name, upload.gcsPath, upload.versionName())
		if err := uploadTarball(ctx, gcs, registry, upload); err != nil {
			return fmt.Errorf("uploading %s to %s: %v", upload.gcsPath, upload.versionName(), err)
		}
	}
	return nil
}

// uploadTarball uploads the tarball unless the version already exists. GCE
// needs the version to hold exactly one file, so an existing version is
// accepted only if its one file has the same content as the tarball.
func uploadTarball(ctx context.Context, gcs gcsReader, registry artifactRegistryClient, upload tarballUpload) error {
	bucket, object, err := splitGCSPath(upload.gcsPath)
	if err != nil {
		return err
	}
	objectAttrs, err := gcs.objectAttrs(ctx, bucket, object)
	if err != nil {
		return err
	}
	existingFiles, err := registry.listFiles(ctx, upload)
	if err != nil {
		return err
	}
	switch len(existingFiles) {
	case 0:
		tarball, err := gcs.newReader(ctx, bucket, object, objectAttrs.Generation)
		if err != nil {
			return err
		}
		defer tarball.Close()
		return registry.upload(ctx, upload, tarball)
	case 1:
		same, err := sameContent(ctx, gcs, objectAttrs, existingFiles[0])
		if err != nil {
			return err
		}
		if !same {
			return errors.New("version already exists with different content")
		}
		fmt.Println("    Version already holds this tarball, skipping upload")
		return nil
	default:
		return fmt.Errorf("version already holds %d files, but GCE needs exactly one", len(existingFiles))
	}
}

// sameContent reports whether file has the same content as the GCS object. It
// compares MD5 hashes, or SHA-256 hashes for composite objects, which have no
// MD5 and must be read to hash them.
func sameContent(ctx context.Context, gcs gcsReader, objectAttrs *storage.ObjectAttrs, file *artifactregistry.GoogleDevtoolsArtifactregistryV1File) (bool, error) {
	if file.SizeBytes != objectAttrs.Size {
		return false, nil
	}
	if len(objectAttrs.MD5) > 0 {
		return fileHash(file, "MD5") == base64.StdEncoding.EncodeToString(objectAttrs.MD5), nil
	}
	tarball, err := gcs.newReader(ctx, objectAttrs.Bucket, objectAttrs.Name, objectAttrs.Generation)
	if err != nil {
		return false, err
	}
	defer tarball.Close()
	hasher := sha256.New()
	if _, err := io.Copy(hasher, tarball); err != nil {
		return false, err
	}
	return fileHash(file, "SHA256") == base64.StdEncoding.EncodeToString(hasher.Sum(nil)), nil
}

// fileHash returns the base64-encoded hash of the given type, or "" if file
// has none.
func fileHash(file *artifactregistry.GoogleDevtoolsArtifactregistryV1File, hashType string) string {
	for _, hash := range file.Hashes {
		if hash.Type == hashType {
			return hash.Value
		}
	}
	return ""
}

// splitGCSPath splits gs://<bucket>/<object> into its bucket and object.
func splitGCSPath(gcsPath string) (string, string, error) {
	bucket, object, found := strings.Cut(strings.TrimPrefix(gcsPath, "gs://"), "/")
	if !strings.HasPrefix(gcsPath, "gs://") || !found || bucket == "" || object == "" {
		return "", "", fmt.Errorf("%q is not a gs://<bucket>/<object> path", gcsPath)
	}
	return bucket, object, nil
}

// withRetries runs call until it succeeds, fails with an error that isn't
// transient, or has run maxAttempts times. The wait between attempts doubles
// each time.
func withRetries(ctx context.Context, call func() error) error {
	delay := retryDelay
	for attempt := 1; ; attempt++ {
		err := call()
		if err == nil || attempt == maxAttempts || !isTransient(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		delay *= 2
	}
}

// isTransient reports whether err is an API error that is worth retrying.
func isTransient(err error) bool {
	var apiErr *googleapi.Error
	return errors.As(err, &apiErr) && (apiErr.Code == http.StatusTooManyRequests || apiErr.Code >= http.StatusInternalServerError)
}

// storageGCSReader is the gcsReader backed by the real GCS client.
type storageGCSReader struct {
	client *storage.Client
}

func (gcs *storageGCSReader) objectAttrs(ctx context.Context, bucket, object string) (*storage.ObjectAttrs, error) {
	return gcs.client.Bucket(bucket).Object(object).Attrs(ctx)
}

// newReader pins the generation so the object can't change between reading
// its attributes and its content, and reads the bytes as stored so a tarball
// uploaded with Content-Encoding: gzip isn't decompressed.
func (gcs *storageGCSReader) newReader(ctx context.Context, bucket, object string, generation int64) (io.ReadCloser, error) {
	return gcs.client.Bucket(bucket).Object(object).Generation(generation).ReadCompressed(true).NewReader(ctx)
}

// serviceArtifactRegistryClient is the artifactRegistryClient backed by the
// real Artifact Registry API.
type serviceArtifactRegistryClient struct {
	service *artifactregistry.Service
}

func (registry *serviceArtifactRegistryClient) listFiles(ctx context.Context, upload tarballUpload) ([]*artifactregistry.GoogleDevtoolsArtifactregistryV1File, error) {
	var files []*artifactregistry.GoogleDevtoolsArtifactregistryV1File
	err := withRetries(ctx, func() error {
		files = nil
		listCall := registry.service.Projects.Locations.Repositories.Files.List(upload.repository).Filter(fmt.Sprintf("owner=%q", upload.versionName()))
		return listCall.Pages(ctx, func(page *artifactregistry.ListFilesResponse) error {
			files = append(files, page.Files...)
			return nil
		})
	})
	return files, err
}

// upload streams the tarball as a chunked resumable upload and waits for
// Artifact Registry to finish processing it.
func (registry *serviceArtifactRegistryClient) upload(ctx context.Context, upload tarballUpload, tarball io.Reader) error {
	request := &artifactregistry.UploadGenericArtifactRequest{
		PackageId: upload.packageID,
		VersionId: upload.versionID,
		Filename:  upload.filename,
	}
	response, err := registry.service.Projects.Locations.Repositories.GenericArtifacts.Upload(upload.repository, request).Media(tarball).Context(ctx).Do()
	if err != nil {
		return err
	}
	operation := response.Operation
	for operation != nil && !operation.Done {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(uploadPollInterval):
		}
		operationName := operation.Name
		err := withRetries(ctx, func() error {
			var getErr error
			operation, getErr = registry.service.Projects.Locations.Operations.Get(operationName).Context(ctx).Do()
			return getErr
		})
		if err != nil {
			return err
		}
	}
	if operation != nil && operation.Error != nil {
		return fmt.Errorf("upload operation %s failed: %s", operation.Name, operation.Error.Message)
	}
	return nil
}
