package audiocore

import (
	"os"
	"time"
)

type fileStamp struct{}

func stamp(*os.File) (fileStamp, bool) { return fileStamp{}, false }

func (fileStamp) newest() time.Time { return time.Time{} }
