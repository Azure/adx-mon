package engine

import (
	"compress/gzip"
	"encoding/base64"
	"html"
	"io"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestKustoQueryLinks(t *testing.T) {
	const query = "print 'test <&> + / ='"
	const database = "Example DB"
	for _, tt := range []struct {
		name     string
		endpoint string
		wantWeb  string
	}{
		{"regional public cluster", "https://example.westus.kusto.windows.net", "https://dataexplorer.azure.com/clusters/example.westus/databases/Example%20DB"},
		{"public cluster with trailing slash", "https://help.kusto.windows.net/", "https://dataexplorer.azure.com/clusters/help/databases/Example%20DB"},
		{"sovereign cluster", "https://example.kusto.usgovcloudapi.net", "https://example.kusto.usgovcloudapi.net/Example%20DB"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			summary, err := KustoQueryLinks("summary", query, tt.endpoint, database)
			require.NoError(t, err)

			_, links, ok := strings.Cut(summary, `Execute in <a href="`)
			require.True(t, ok)
			href, _, ok := strings.Cut(links, `">[Web]</a>`)
			require.True(t, ok)
			web, err := url.Parse(html.UnescapeString(href))
			require.NoError(t, err)
			payload := web.Query().Get("query")
			web.RawQuery = ""
			require.Equal(t, tt.wantWeb, web.String())

			zipped := base64.NewDecoder(base64.StdEncoding, strings.NewReader(payload))
			reader, err := gzip.NewReader(zipped)
			require.NoError(t, err)
			decoded, err := io.ReadAll(reader)
			require.NoError(t, err)
			require.NoError(t, reader.Close())
			require.Equal(t, query, string(decoded))

			desktop := strings.TrimSuffix(tt.endpoint, "/") + "/" + database + "?query=" + payload
			require.Contains(t, summary, `href="`+desktop+`&web=0">[Desktop]`)
			require.Contains(t, summary, `href="`+desktop+`&saw=1">[Desktop (SAW)]`)
		})
	}
}
