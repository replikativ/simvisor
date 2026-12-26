// Copyright 2025 The gVisor Authors.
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

// Package checkpointfiles defines constants used when sentry state is
// checkpointed to multiple files in a directory rather than to an opaque FD.
package checkpointfiles

import (
	"fmt"
	"strings"
)

// Files common to both full and filesystem checkpoints:
const (
	// PagesMetadataFileName is the file in an image-path directory containing
	// MemoryFile metadata.
	PagesMetadataFileName = "pages_meta.img"

	// PagesFileName is the file in an image-path directory containing
	// MemoryFile page contents.
	PagesFileName = "pages.img"
)

// Files specific to full checkpoints:
const (
	// StateFileName is the file in an image-path directory which contains the
	// sentry object graph.
	StateFileName = "checkpoint.img"
)

// Files specific to filesystem checkpoints (see fscheckpoint package for
// details):
const (
	FSCheckpointDir              = "fs"
	FSCheckpointManifestFileName = "fscheckpoint.pb"
	FSCheckpointMultiTarFileName = "multitar.img"
)

// PrefixFileName returns name prefixed with prefix if prefix ends with "/",
// prefix + "_" + name if prefix is non-empty, or name unchanged if prefix is
// empty.
func PrefixFileName(prefix, name string) string {
	if prefix == "" {
		return name
	}
	if strings.HasSuffix(prefix, "/") {
		return prefix + name
	}
	return prefix + "_" + name
}

// BasePagesFileName returns the name of the file in an image-path directory
// that is the pages file with number i, starting at 0 with the oldest, of the
// checkpoints that an incremental checkpoint is based on. If a sandbox was
// restored from base pages files 0 to n-1 and PagesFileName, then the latter
// is base pages file n of an incremental checkpoint of that sandbox.
func BasePagesFileName(i int) string {
	return fmt.Sprintf("base_%d.img", i)
}
