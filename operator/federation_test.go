package operator

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	adxmonv1 "github.com/Azure/adx-mon/api/v1"
	"github.com/Azure/adx-mon/pkg/testutils"
	"github.com/Azure/adx-mon/pkg/testutils/kustainer"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
)

func TestFederationOptions(t *testing.T) {
	const extend = " | extend current_cluster = X.$current_cluster_endpoint"
	for _, tt := range []struct {
		name  string
		spec  adxmonv1.ADXClusterFederationSpec
		group string
		extra string
	}{
		{"defaults", adxmonv1.ADXClusterFederationSpec{}, "LogsSpoke", ""},
		{"suffix only", adxmonv1.ADXClusterFederationSpec{EntityGroupSuffix: "_Group2"}, "Logs_Group2", ""},
		{"endpoint only", adxmonv1.ADXClusterFederationSpec{IncludeCurrentCluster: true}, "LogsSpoke", extend},
		{"both", adxmonv1.ADXClusterFederationSpec{EntityGroupSuffix: "Spokes", IncludeCurrentCluster: true}, "LogsSpokes", extend},
	} {
		t.Run(tt.name, func(t *testing.T) {
			opts, err := newFederationOptions(&tt.spec)
			require.NoError(t, err)
			state := NewFederationState()
			for _, host := range []string{"east", "west", "north", "south"} {
				state.processHeartbeatRow(HeartbeatRow{
					ClusterEndpoint: "https://" + host + ".example.net",
					Schema:          json.RawMessage(`[{"database":"Logs","tables":["Events"],"views":["Recent"]}]`),
				})
			}
			group := generateEntityGroupDefinitions(state.SpokeDBEndpoints, []string{"Logs"}, opts)["Logs"][0]
			require.Equal(t, tt.group, group.name)
			require.Len(t, group.entities, 4)
			functions := generateKustoFunctionDefinitions(state.DBTableEndpoints, opts)
			require.Equal(t, []string{
				".create-or-alter function with (skipvalidation=true) Events() { macro-expand isfuzzy=true best_effort=true " + tt.group + " as X ( X.Events" + tt.extra + " ) }",
				".create-or-alter function with (skipvalidation=true) Recent() { macro-expand isfuzzy=true best_effort=true " + tt.group + " as X ( X.Recent" + tt.extra + " ) }",
			}, functions["Logs"])
		})
	}
}

func TestFederationGroupSuffixValidation(t *testing.T) {
	_, err := newFederationOptions(&adxmonv1.ADXClusterFederationSpec{EntityGroupSuffix: strings.Repeat("a", 64)})
	require.NoError(t, err)
	for _, suffix := range []string{"bad name", "Spoke)", "Spoke\n", strings.Repeat("a", 65)} {
		_, err := newFederationOptions(&adxmonv1.ADXClusterFederationSpec{EntityGroupSuffix: suffix})
		require.ErrorContains(t, err, "entityGroupSuffix")
	}
}

func TestFederationUnusableHeartbeats(t *testing.T) {
	state := NewFederationState()
	for _, schema := range []string{"", "null", "[]"} {
		state.processHeartbeatRow(HeartbeatRow{ClusterEndpoint: "east", Schema: json.RawMessage(schema)})
	}
	require.Zero(t, state.EndpointCount)
	require.Len(t, state.ParseErrors, 3)
	require.Contains(t, state.ParseErrors[0], "east: null heartbeat schema")
	require.Contains(t, state.ParseErrors[1], "east: null heartbeat schema")
	require.Contains(t, state.ParseErrors[2], "east: heartbeat reports no databases")
	require.Empty(t, generateEntityGroupDefinitions(state.SpokeDBEndpoints, []string{"Logs"}, federationOptions{}))
}

func TestNormalizeEndpoint(t *testing.T) {
	require.Equal(t, "east.example.net", normalizeEndpoint("EAST.example.net/"))
	require.Equal(t, "east-1.example.net:443", normalizeEndpoint("HtTpS://East-1.example.net:443/"))

	for _, endpoint := range []string{
		"http://EAST.example.net/",
		"https://EAST.example.net/path",
		"https://EAST.example.net//",
		"https://EAST.example.net?query",
		"https://",
	} {
		require.Equal(t, endpoint, normalizeEndpoint(endpoint))
	}
}

func TestEntityKey(t *testing.T) {
	require.Equal(t, "cluster('east').database('Logs')", entityKey("cluster('HTTPS://EAST/').database('Logs')"))
	for _, entity := range []string{
		"cluster('HTTPS://EAST/').database('Logs').Events",
		"cluster('HTTPS://EAST/').database('')",
		"cluster('HTTPS://EAST/path').database('Logs')",
	} {
		require.Equal(t, entity, entityKey(entity))
	}
}

func TestFederationGroupMembership(t *testing.T) {
	spokes := map[string][]string{
		"Logs":  {"https://east.example.net/", "west.example.net", "HTTPS://EAST.example.net"},
		"Empty": {},
	}
	groups := generateEntityGroupDefinitions(spokes, []string{"Hub"}, federationOptions{})["Hub"]
	require.Len(t, groups, 1)
	group := groups[0]
	require.Len(t, group.entities, 2)
	const east = "cluster('east.example.net').database('Logs')"
	const west = "cluster('https://WEST.example.net/').database('Logs')"
	require.True(t, group.matches([]string{west, east}))
	require.False(t, group.matches([]string{east, east}))
	require.False(t, group.matches([]string{east, "cluster('west.example.net').database('logs')"}))
	require.False(t, group.matches([]string{east, "cluster('http://west.example.net').database('Logs')"}))
	require.False(t, group.matches([]string{east, "cluster('west.example.net:9999').database('Logs')"}))
	require.False(t, group.matches([]string{east, west, "cluster('old').database('Logs')"}))
}

// Exercise the SDK's management response decoding without a live cluster.
func TestReconcileFederationGroups(t *testing.T) {
	const list = ".show entity_groups | project Name, Entities=tostring(Entities)"
	const create = ".create entity_group LogsSpokes (cluster('https://east').database('Logs'))"
	const alter = ".alter entity_group LogsSpokes (cluster('https://east').database('Logs'))"
	for _, tt := range []struct {
		name    string
		rows    string
		want    []string
		fail    string
		wantErr string
	}{
		{"missing", `[["Other","[]"]]`, []string{list, create}, "", ""},
		{"unchanged", `[["LogsSpokes","[\"cluster('east').database('Logs')\"]"]]`, []string{list}, "", ""},
		{"changed", `[["LogsSpokes","[\"cluster('west').database('Logs')\"]"]]`, []string{list, alter}, "", ""},
		{"invalid metadata", `[["LogsSpokes","not JSON"]]`, []string{list}, "", "read members of Hub.LogsSpokes"},
		{"list failed", `[]`, []string{list}, list, "list entity groups in Hub"},
		{"write failed", `[]`, []string{list, create}, create, "update entity group Hub.LogsSpokes"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var commands []string
			server := newKustoManagementServer(t, func(w http.ResponseWriter, r *http.Request) {
				var req struct{ DB, CSL string }
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.DB != "Hub" {
					t.Errorf("unexpected request: %v, %v", req, err)
					http.Error(w, "bad request", http.StatusBadRequest)
					return
				}
				commands = append(commands, req.CSL)
				w.Header().Set("Content-Type", "application/json")
				if req.CSL == tt.fail {
					w.WriteHeader(http.StatusBadRequest)
					fmt.Fprint(w, `{"error":{"code":"BadRequest","message":"command failed"}}`)
					return
				}
				fmt.Fprintf(w, `{"Tables":[{"TableName":"Table_0","Columns":[
					{"ColumnName":"Name","ColumnType":"string","DataType":"String"},
					{"ColumnName":"Entities","ColumnType":"string","DataType":"String"}],"Rows":%s}]}`, tt.rows)
			})
			client, err := newHeartbeatKustoClient(server.URL, "")
			require.NoError(t, err)
			defer client.Close()
			groups := generateEntityGroupDefinitions(map[string][]string{"Logs": {"https://east"}}, []string{"Hub"}, federationOptions{suffix: "Spokes"})
			err = reconcileFederationGroups(t.Context(), client, groups)
			server.Close()
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tt.want, commands)
		})
	}
}

func TestFederationGroupPublication(t *testing.T) {
	testutils.IntegrationTest(t)
	ctx := t.Context()
	container, err := kustainer.Run(ctx, "mcr.microsoft.com/azuredataexplorer/kustainer-linux:latest", kustainer.WithStarted())
	testcontainers.CleanupContainer(t, container)
	require.NoError(t, err)
	client, err := newHeartbeatKustoClient(container.ConnectionUrl(), "")
	require.NoError(t, err)
	defer client.Close()
	const db = "NetDefaultDB"
	for _, endpoints := range [][]string{{"a.kusto.windows.net"}, {"a.kusto.windows.net", "b.kusto.windows.net"}, {"b.kusto.windows.net"}} {
		groups := generateEntityGroupDefinitions(map[string][]string{"Logs": endpoints}, []string{db}, federationOptions{})
		require.NoError(t, reconcileFederationGroups(ctx, client, groups))
		current, err := listFederationGroups(ctx, client, db)
		require.NoError(t, err)
		require.ElementsMatch(t, groups[db][0].entities, current["LogsSpoke"])
	}
}
