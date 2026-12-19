// Copyright (C) 2026 Intel Corporation
// SPDX-License-Identifier: Apache-2.0

package communication

import (
	"os"

	"github.com/omec-project/amf/logger"
	"github.com/omec-project/amf/util"
)

// removeMultipartTempFiles removes the temp files the multipart decoder wrote for a request's
// binary parts. A file the procedure has already read and removed, or a part that was absent,
// is skipped.
func removeMultipartTempFiles(files ...*os.File) {
	for _, file := range files {
		if err := util.CleanupBinaryTempFile(file); err != nil {
			logger.CommLog.Warnf("could not remove a multipart temp file: %+v", err)
		}
	}
}
