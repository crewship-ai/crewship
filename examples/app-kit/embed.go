// Package appkitsamples holds the sample App that a new App can start from.
package appkitsamples

import "embed"

// Garden is the page a company has for one customer. The folder cs replaces
// the texts, the rows and the documents with Czech ones; the pictures, the logo
// and the model are shared.
//
//go:embed garden
var Garden embed.FS
