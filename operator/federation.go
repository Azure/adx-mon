package operator

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	adxmonv1 "github.com/Azure/adx-mon/api/v1"
	"github.com/Azure/adx-mon/pkg/logger"
	"github.com/Azure/azure-kusto-go/azkustodata"
	"github.com/Azure/azure-kusto-go/azkustodata/kql"
)

type federationOptions struct {
	suffix                string
	includeCurrentCluster bool
}

var validGroupSuffix = regexp.MustCompile(`^[a-zA-Z0-9_]{1,64}$`)

func newFederationOptions(spec *adxmonv1.ADXClusterFederationSpec) (federationOptions, error) {
	if spec.EntityGroupSuffix != "" && !validGroupSuffix.MatchString(spec.EntityGroupSuffix) {
		return federationOptions{}, fmt.Errorf("invalid entityGroupSuffix %q", spec.EntityGroupSuffix)
	}
	return federationOptions{
		suffix:                spec.EntityGroupSuffix,
		includeCurrentCluster: spec.IncludeCurrentCluster,
	}, nil
}

func (o federationOptions) groupName(db string) string {
	return db + cmp.Or(o.suffix, "Spoke")
}

type federationGroup struct {
	name     string
	entities []string
}

var databaseEntity = regexp.MustCompile(`^cluster\('([^']+)'\)\.database\('([^']+)'\)$`)
var endpointHost = regexp.MustCompile(`^[a-zA-Z0-9_.:-]+$`)

// Only normalize bare hosts and HTTPS endpoints.
func normalizeEndpoint(endpoint string) string {
	host := endpoint
	if scheme, rest, ok := strings.Cut(endpoint, "://"); ok && strings.EqualFold(scheme, "https") {
		host = rest
	}
	host = strings.TrimSuffix(host, "/")
	if !endpointHost.MatchString(host) {
		return endpoint
	}
	return strings.ToLower(host)
}

func entityKey(entity string) string {
	match := databaseEntity.FindStringSubmatch(entity)
	if match == nil {
		return entity
	}
	return fmt.Sprintf("cluster('%s').database('%s')", normalizeEndpoint(match[1]), match[2])
}

func generateEntityGroupDefinitions(spokes map[string][]string, hubs []string, opts federationOptions) map[string][]federationGroup {
	result := make(map[string][]federationGroup)
	for _, db := range slices.Sorted(maps.Keys(spokes)) {
		if len(spokes[db]) == 0 {
			continue
		}
		group := federationGroup{name: opts.groupName(db)}
		seen := make(map[string]bool)
		for _, endpoint := range slices.Sorted(slices.Values(spokes[db])) {
			entity := fmt.Sprintf("cluster('%s').database('%s')", endpoint, db)
			key := entityKey(entity)
			if !seen[key] {
				seen[key] = true
				group.entities = append(group.entities, entity)
			}
		}
		// Cross-database queries need every spoke group in every hub database.
		for _, hub := range hubs {
			result[hub] = append(result[hub], group)
		}
	}
	return result
}

func (g federationGroup) matches(current []string) bool {
	if len(current) != len(g.entities) {
		return false
	}
	members := make(map[string]bool, len(current))
	for _, entity := range current {
		members[entityKey(entity)] = true
	}
	for _, entity := range g.entities {
		if !members[entityKey(entity)] {
			return false
		}
	}
	return true
}

func (g federationGroup) statement(existing map[string][]string) string {
	verb := "create"
	if current, exists := existing[g.name]; exists {
		if g.matches(current) {
			return ""
		}
		verb = "alter"
	}
	return fmt.Sprintf(".%s entity_group %s (%s)", verb, g.name, strings.Join(g.entities, ", "))
}

func listFederationGroups(ctx context.Context, client *azkustodata.Client, db string) (map[string][]string, error) {
	rows, err := client.Mgmt(ctx, db, kql.New(".show entity_groups | project Name, Entities=tostring(Entities)"))
	if err != nil {
		return nil, fmt.Errorf("list entity groups in %s: %w", db, err)
	}
	current := make(map[string][]string)
	for _, table := range rows.Tables() {
		if !table.IsPrimaryResult() {
			continue
		}
		for _, row := range table.Rows() {
			var group struct {
				Name     string `kusto:"Name"`
				Entities string `kusto:"Entities"`
			}
			if err := row.ToStruct(&group); err != nil {
				return nil, fmt.Errorf("read entity group in %s: %w", db, err)
			}
			var members []string
			if err := json.Unmarshal([]byte(group.Entities), &members); err != nil {
				return nil, fmt.Errorf("read members of %s.%s: %w", db, group.Name, err)
			}
			current[group.Name] = members
		}
	}
	return current, nil
}

func reconcileFederationGroups(ctx context.Context, client *azkustodata.Client, desired map[string][]federationGroup) error {
	for _, db := range slices.Sorted(maps.Keys(desired)) {
		current, err := listFederationGroups(ctx, client, db)
		if err != nil {
			return err
		}
		for _, group := range desired[db] {
			stmt := group.statement(current)
			if stmt == "" {
				continue
			}
			logger.Infof("Updating entity group %s.%s: current=%d desired=%d", db, group.name, len(current[group.name]), len(group.entities))
			if _, err := client.Mgmt(ctx, db, kql.New("").AddUnsafe(stmt)); err != nil {
				return fmt.Errorf("update entity group %s.%s: %w", db, group.name, err)
			}
		}
	}
	return nil
}
