// Copyright (c) 2026 The OBTC developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package pathutil

import (
	"errors"
	"os"
	"time"

	"golang.org/x/sys/windows"
)

// ReplaceFile publishes a closed, staged file without first removing the
// destination. On Windows a reader may briefly prevent replacement.
func ReplaceFile(source, target string) error {
	return retryReplace(func() error { return os.Rename(source, target) })
}

// Concurrent replacements on Windows can leave the destination briefly
// unavailable. Retry the rename of the same closed file for at most 127 ms
// of backoff. Never unlink the destination or invoke the writer twice.
func retryReplace(rename func() error) error {
	for attempt := 0; ; attempt++ {
		err := rename()
		if attempt == 7 || (!errors.Is(err, windows.ERROR_ACCESS_DENIED) &&
			!errors.Is(err, windows.ERROR_SHARING_VIOLATION)) {
			return err
		}
		time.Sleep(time.Millisecond << attempt)
	}
}
