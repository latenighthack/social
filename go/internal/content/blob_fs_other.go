//go:build !unix

package content

import "io/fs"

func fileID(fs.FileInfo) uint64 { return 0 }
