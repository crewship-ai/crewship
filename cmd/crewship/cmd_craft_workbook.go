package main

import (
	"bufio"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/ratelimitcfg"
)

const (
	craftWorkbookMedia = "application/octet-stream"
	craftWorkbookLimit = ratelimitcfg.MaxWorkbookMiB << 20
)

// Size pipes before posting so a limit cannot turn a longer input into a
// successful truncated upload. Regular files stream directly from disk.
func craftInitializeWorkbook(cmd *cobra.Command, args []string, file *os.File, input *bufio.Reader) error {
	var size int64
	if file != nil {
		info, err := file.Stat()
		if err != nil {
			return fmt.Errorf("cannot inspect workbook")
		}
		if info.Mode().IsRegular() {
			size = info.Size()
		}
	}
	var body io.Reader = input
	if size == 0 {
		tmp, err := os.CreateTemp("", "crewship-workbook-*")
		if err != nil {
			return fmt.Errorf("cannot create temporary workbook")
		}
		defer os.Remove(tmp.Name())
		defer tmp.Close()
		size, err = io.Copy(tmp, io.LimitReader(input, craftWorkbookLimit+1))
		if err != nil {
			return fmt.Errorf("cannot buffer workbook")
		}
		body = io.NewSectionReader(tmp, 0, size)
	}
	if size > craftWorkbookLimit {
		return fmt.Errorf("workbook exceeds %d MiB", ratelimitcfg.MaxWorkbookMiB)
	}
	c, err := pageClient()
	if err != nil {
		return err
	}
	c = c.WithContext(cmd.Context())
	req, err := c.NewRequest(cmd.Context(), http.MethodPost, "/api/v1/pages/"+pagePathEscape(args[0])+"/craft/initialize", body)
	if err != nil {
		return craftTransportError("native initialization request failed")
	}
	req.ContentLength = size
	req.Header.Set("Content-Type", craftWorkbookMedia)
	req.Header.Set("X-Craft-Metadata", base64.RawURLEncoding.EncodeToString([]byte(`{"application_id":"gridcraft"}`)))
	client := uploadHTTPClient(c)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, err := client.Do(req)
	return craftInitializeResponse(cmd, args, c, "gridcraft", response, err)
}

func craftWorkbookVersion(cmd *cobra.Command, response *http.Response, version, output, token string) error {
	invalid := fmt.Errorf("invalid native workbook version response")
	var length uint32
	if response.StatusCode != http.StatusOK || binary.Read(response.Body, binary.BigEndian, &length) != nil || length == 0 || length > craftNativeVersionsLimit {
		return invalid
	}
	meta := make([]byte, length)
	if _, err := io.ReadFull(response.Body, meta); err != nil {
		return invalid
	}
	var header struct {
		Application string          `json:"applicationId" yaml:"applicationId"`
		Version     string          `json:"version" yaml:"version"`
		Bytes       json.RawMessage `json:"bytes" yaml:"bytes"`
	}
	if json.Unmarshal(meta, &header) != nil || header.Application != "gridcraft" || header.Version != version || header.Bytes != nil {
		return invalid
	}
	if response.ContentLength >= 0 {
		size := response.ContentLength - 4 - int64(length)
		if size <= 0 || size > craftWorkbookLimit {
			return invalid
		}
	}
	var dst io.Writer = cmd.OutOrStdout()
	var file *cli.AtomicFile
	if output != "-" {
		var err error
		file, err = cli.NewAtomicFile(output)
		if err != nil {
			return fmt.Errorf("write %s: %w", output, err)
		}
		defer file.Close()
		dst = file
	}
	n, err := io.Copy(dst, io.LimitReader(response.Body, craftWorkbookLimit))
	if err != nil {
		return fmt.Errorf("cannot transfer workbook version")
	}
	if n == 0 {
		return invalid
	}
	if n == craftWorkbookLimit {
		var extra [1]byte
		if _, err := io.ReadFull(response.Body, extra[:]); err != io.EOF {
			return invalid
		}
	}
	if file == nil {
		return nil
	}
	if err := file.Commit(); err != nil {
		return fmt.Errorf("write %s: %w", output, err)
	}
	return craftEmit(cmd, meta, token)
}
