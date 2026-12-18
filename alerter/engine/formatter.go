package engine

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"fmt"
	"html"
	"net/url"
	"strings"
)

// KustoDeepLink returns an encoded string that can be used to create a deep link to a Kusto query.
func KustoDeepLink(q string) (string, error) {
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	if _, err := w.Write([]byte(q)); err != nil {
		return "", err
	}

	if err := w.Flush(); err != nil {
		return "", err
	}

	if err := w.Close(); err != nil {
		return "", err
	}

	return base64.StdEncoding.EncodeToString(b.Bytes()), nil
}

// KustoQueryLinks returns a string containing HTML links to the Kusto query in both the web and desktop UI.
func KustoQueryLinks(preText, query, endpoint, database string) (string, error) {
	encodedQuery, err := KustoDeepLink(query)
	if err != nil {
		return "", fmt.Errorf("failed to create kusto deep link: %w", err)
	}

	if !strings.HasSuffix(endpoint, "/") {
		endpoint = endpoint + "/"
	}

	// Setup the Kusto query deep links
	link := "Execute in "
	link += fmt.Sprintf(`<a href="%s">[Web]</a> `, html.EscapeString(kustoWebQueryURL(endpoint, database, encodedQuery)))
	link += fmt.Sprintf(`<a href="%s%s?query=%s&web=0">[Desktop]</a> `, endpoint, database, encodedQuery)
	link += fmt.Sprintf(`<a href="%s%s?query=%s&saw=1">[Desktop (SAW)]</a>`, endpoint, database, encodedQuery)

	escapedQuery := html.EscapeString(query) // Escape html within the kusto query since we are rendering it within html tags
	summary := fmt.Sprintf("%s<br/><br/>%s<br/><details><summary>Click here to show query</summary><pre>%s</pre></details>", preText, link, escapedQuery)
	summary = strings.TrimSpace(summary)
	return summary, nil
}

func kustoWebQueryURL(endpoint, database, encodedQuery string) string {
	queryParam := "?query=" + url.QueryEscape(encodedQuery)
	if u, err := url.Parse(endpoint); err == nil && u.Scheme == "https" {
		if cluster, ok := strings.CutSuffix(strings.ToLower(u.Hostname()), ".kusto.windows.net"); ok && cluster != "" {
			return "https://dataexplorer.azure.com/clusters/" + url.PathEscape(cluster) +
				"/databases/" + url.PathEscape(database) + queryParam
		}
	}

	return endpoint + database + queryParam
}

func throttledNotificationSummary(throttled *ThrottledNotificationsError) string {
	var summary strings.Builder
	summary.WriteString("This alert has been throttled by ADX-Mon due to too many notifications. Please reduce the number of notifications for this alert.")
	if len(throttled.Notifications) > 0 {
		summary.WriteString("<br/><br/>Alerts suppressed by throttling:<br/><table><thead><tr><th>Severity</th><th>Title</th></tr></thead><tbody>")
		for _, notification := range throttled.Notifications {
			fmt.Fprintf(&summary, "<tr><td>%d</td><td>%s</td></tr>", clampInt64ToInt(notification.Severity), html.EscapeString(notification.Title))
		}
		summary.WriteString("</tbody></table>")
	}
	if omitted := throttled.Total - len(throttled.Notifications); omitted > 0 {
		fmt.Fprintf(&summary, "<br/>%d additional suppressed alerts are not shown. Use the query below to view all results.", omitted)
	}
	return summary.String()
}
