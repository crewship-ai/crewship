package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/spf13/cobra"
)

// craftInitializeApplication maps --application to the server's application ID.
func craftInitializeApplication(cmd *cobra.Command) (string, error) {
	name, _ := cmd.Flags().GetString("application")
	switch name {
	case "", "word", "wordcraft":
		return "wordcraft", nil
	case "sheet", "gridcraft":
		return "gridcraft", nil
	}
	return "", cli.WithExitCode(errors.New(`--application must be "word" or "sheet"`), cli.ExitValidation)
}

func craftInitialize(cmd *cobra.Command, args []string) error {
	application, err := craftInitializeApplication(cmd)
	if err != nil {
		return err
	}
	name, err := cmd.Flags().GetString("file")
	if err != nil || name == "" {
		return fmt.Errorf("native initialization requires --file")
	}
	input := cmd.InOrStdin()
	var file *os.File
	if name != "-" {
		f, e := os.Open(name)
		if e != nil {
			return fmt.Errorf("cannot read native document file")
		}
		defer f.Close()
		file = f
		input = f
	}
	if application == "gridcraft" {
		reader := bufio.NewReader(input)
		// XLSX and XLSM both start with a ZIP local file header. Legacy Sheet
		// JSON keeps its existing transport regardless of the file extension.
		if prefix, _ := reader.Peek(4); string(prefix) == "PK\x03\x04" {
			return craftInitializeWorkbook(cmd, args, file, reader)
		}
		input = reader
	}
	native, err := io.ReadAll(io.LimitReader(input, craftNativeBytesLimit+1))
	if err != nil || len(native) == 0 || len(native) > craftNativeBytesLimit {
		return fmt.Errorf("document file must contain 1 byte to 32 MiB")
	}
	c, err := pageClient()
	if err != nil {
		return err
	}
	return craftInitializeBytes(cmd, args, c.WithContext(cmd.Context()), application, native)
}

// craftInitializeBytes publishes native document bytes into an empty owned
// Page and runs the admission, as `craft initialize` and `craft import` do.
func craftInitializeBytes(cmd *cobra.Command, args []string, c *cli.Client, application string, native []byte) error {
	body := struct {
		Application string `json:"application_id" yaml:"application_id"`
		Bytes       []byte `json:"bytes" yaml:"bytes"`
	}{application, native}
	response, err := c.Post("/api/v1/pages/"+pagePathEscape(args[0])+"/craft/initialize", body)
	return craftInitializeResponse(cmd, args, c, application, response, err)
}

func craftInitializeResponse(cmd *cobra.Command, args []string, c *cli.Client, application string, response *http.Response, err error) error {
	if err != nil {
		return craftTransportError("native initialization request failed")
	}
	defer response.Body.Close()
	if response.StatusCode != 201 {
		if response.StatusCode < 200 || response.StatusCode >= 300 {
			return craftHTTPError(response, "")
		}
		return fmt.Errorf("native initialization HTTP %d", response.StatusCode)
	}
	return craftUseAdmission(cmd, args, c, response, application)
}
