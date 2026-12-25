package wordcraft

import (
	"fmt"
	"runtime"
	"runtime/debug"
	"strings"
	"time"
)

// largeDocument is a saved document near the size limit: a picture and a long
// text with a table.
func largeDocument(media, paragraphs int) []byte {
	var b strings.Builder
	b.WriteString(`{"media":{"image1.png":"` + strings.Repeat("QUJD", media/4) + `"},"body":[`)
	for i := range paragraphs {
		text := fmt.Sprintf("TEST odstavec %d s běžně dlouhým textem a částkou %d Kč.", i, i*7)
		run := fmt.Sprintf(`{"kind":"para","text":%q,"runs":[{"len":%d,"props":{"size":11,"bold":true,"font":"Calibri"}}],"props":{"align":"left","spaceAfter":8}}`, text, len(text))
		if i%10 == 9 {
			run = `{"kind":"table","rows":[{"cells":[{"blocks":[` + run + `]}]}]}`
		}
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(run)
	}
	b.WriteString(`],"lastSection":{"headers":{"default":1}},"parts":{"1":{"kind":"header","blocks":[{"kind":"para","text":"Hlava","runs":[{"len":5,"props":{}}]}]}}}`)
	return []byte(b.String())
}

// peakHeap is the most heap f held at once above what was there before.
func peakHeap(f func()) uint64 {
	defer debug.SetGCPercent(debug.SetGCPercent(5))
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	before, peak := m.HeapAlloc, uint64(0)
	done, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		var m runtime.MemStats
		for {
			runtime.ReadMemStats(&m)
			if m.HeapAlloc > before {
				peak = max(peak, m.HeapAlloc-before)
			}
			select {
			case <-done:
				return
			default:
				time.Sleep(5 * time.Millisecond)
			}
		}
	}()
	f()
	close(done)
	<-stopped
	return peak
}
