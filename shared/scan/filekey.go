package scan

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"strconv"
)

func hashKey(fi fs.FileInfo, name string) string {
	h := sha256.Sum256([]byte(strconv.FormatInt(fi.Size(), 10) + "\x00" + strconv.FormatInt(fi.ModTime().UnixMilli(), 10) + "\x00" + name))
	return "h:" + hex.EncodeToString(h[:16])
}
