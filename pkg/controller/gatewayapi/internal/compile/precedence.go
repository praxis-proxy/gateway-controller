package compile

import (
	"cmp"
	"slices"
)

// gateway api gives a request to the most specific listener whose hostname
// fits it, then serves it from the first of that listener's matches that fits,
// in an order led by hostname specificity; the praxis router prefers the
// longer path, then more host and header constraints, then config order. plan
// makes the second behave as the first:
//
//   - entries are ranked by their listener, then in gateway api order, and a
//     listener that a less specific one overlaps ends with a catch-all that
//     answers 404, so no request falls through to a less specific listener
//   - routes are listed in that order, which settles praxis ties
//   - an entry that praxis would lose to a later one on a longer or exact path
//     gets a shadow route on that path, for the requests both fit
//   - on one path, a route that praxis would lose to a later one with more
//     constraints requires marker headers that every request carries, or,
//     past the limit, gets a shadow with the later one's headers as well

type match struct {
	path pathKey
	// length is the path as written, which is what precedence counts
	length int
	// headers carry the method as one more, which praxis counts and gateway api does not
	headers headerSet
	method  bool
}

// headerCount is the header matches gateway api counts
func (m *match) headerCount() int {
	if m.method {
		return len(m.headers) - 1
	}
	return len(m.headers)
}

// entry is one match of a rule on one of its hostnames on one listener
type entry struct {
	unit  *unit
	host  string
	match *match
	// rank is the listener's, most specific first
	rank int
	// number of the match in its rule
	number int
	// index in precedence order
	index int
}

func comparePrecedence(left, right *entry) int {
	return cmp.Or(
		cmp.Compare(left.rank, right.rank),
		cmp.Compare(boolRank(left.unit.blocker != nil), boolRank(right.unit.blocker != nil)),
		compareHosts(left.host, right.host),
		cmp.Compare(pathClass(right.match.path), pathClass(left.match.path)),
		cmp.Compare(right.match.length, left.match.length),
		cmp.Compare(boolRank(right.match.method), boolRank(left.match.method)),
		cmp.Compare(right.match.headerCount(), left.match.headerCount()),
		left.unit.source.Created.Compare(right.unit.source.Created),
		compareSources(left.unit, right.unit),
		cmp.Compare(left.number, right.number),
		cmp.Compare(left.host, right.host),
	)
}

func pathClass(key pathKey) int {
	return boolRank(key.exact)
}

func boolRank(value bool) int {
	if value {
		return 1
	}
	return 0
}

// listenerRanks orders a port's listeners from the most specific hostname, as
// gateway api picks among those that fit a request: exact, then the wildcard of
// more labels, then none
func listenerRanks(hostnames []string) []int {
	order := make([]int, len(hostnames))
	for at := range order {
		order[at] = at
	}
	slices.SortFunc(order, func(left, right int) int {
		return cmp.Or(compareHosts(hostnames[left], hostnames[right]), cmp.Compare(hostnames[left], hostnames[right]))
	})
	ranks := make([]int, len(hostnames))
	for rank, at := range order {
		ranks[at] = rank
	}
	return ranks
}

func precedenceOrder(units []*unit, ranks []int) []*entry {
	var entries []*entry
	for _, served := range units {
		for _, on := range served.attachments {
			for number := range served.matches {
				for _, host := range on.hosts {
					entries = append(entries, &entry{
						unit: served, host: host, match: &served.matches[number], number: number, rank: ranks[on.listener],
					})
				}
			}
		}
	}
	slices.SortFunc(entries, comparePrecedence)
	for index, ranked := range entries {
		ranked.index = index
	}
	return entries
}

type route struct {
	host    string
	path    pathKey
	headers headerSet
	unit    *unit
	// order is the precedence index of the entry the route serves, then of
	// the entry it shadows; a shadow in place of markers shares the order of
	// the route it stands in for, and comes before it
	order [2]int
	// pad is the number of marker headers the route also requires
	pad int
}

const ownRoute = -1

func compareOrder(left, right route) int {
	return cmp.Or(cmp.Compare(left.order[0], right.order[0]), cmp.Compare(left.order[1], right.order[1]))
}

// constraints is what the praxis router counts, before padding
func (r *route) constraints() int {
	if r.host == "" {
		return len(r.headers)
	}
	return len(r.headers) + 1
}

// plan returns the route table, in which no route needs more than limit markers
func plan(units []*unit, ranks []int, limit int) []route {
	groups := map[pathKey][]*entry{}
	var keys []pathKey
	for _, ranked := range precedenceOrder(units, ranks) {
		if _, seen := groups[ranked.match.path]; !seen {
			keys = append(keys, ranked.match.path)
		}
		groups[ranked.match.path] = append(groups[ranked.match.path], ranked)
	}
	table := make([]route, 0, len(keys))
	for _, key := range keys {
		table = append(table, pad(prune(candidates(key, groups)), limit)...)
	}
	// stable, so that shadows in place of markers stay before their route
	slices.SortStableFunc(table, compareOrder)
	return table
}

// candidates lists the routes on one path in precedence order: its own
// entries, and a shadow for each earlier entry on a wider path that can fit a
// request an own entry fits, which praxis would otherwise give the own entry
func candidates(key pathKey, groups map[pathKey][]*entry) []route {
	own := groups[key]
	routes := make([]route, 0, len(own))
	for _, lower := range own {
		routes = append(routes, route{
			host: lower.host, path: key, headers: lower.match.headers, unit: lower.unit,
			order: [2]int{lower.index, ownRoute},
		})
	}
	for _, wider := range key.wider() {
		for _, higher := range groups[wider] {
			for _, lower := range own {
				host, overlap := hostMeet(higher.host, lower.host)
				if higher.index > lower.index || !overlap || !higher.match.headers.consistent(lower.match.headers) {
					continue
				}
				routes = append(routes, route{
					host: host, path: key, headers: higher.match.headers.union(lower.match.headers),
					unit: higher.unit, order: [2]int{higher.index, lower.index},
				})
			}
		}
	}
	slices.SortFunc(routes, compareOrder)
	return routes
}

// hostMeet is the hostname of the requests both hostnames fit, which is the
// narrower of the two, as a router hostname nests in any other it overlaps
func hostMeet(left, right string) (string, bool) {
	switch {
	case hostCovers(left, right):
		return right, true
	case hostCovers(right, left):
		return left, true
	}
	return "", false
}

// prune drops a route that an earlier one fits whenever it fits
func prune(routes []route) []route {
	kept := routes[:0]
	for _, candidate := range routes {
		dominated := slices.ContainsFunc(kept, func(earlier route) bool {
			return hostCovers(earlier.host, candidate.host) && earlier.headers.within(candidate.headers)
		})
		if !dominated {
			kept = append(kept, candidate)
		}
	}
	return kept
}

// pad gives each route on one path as many constraints as any later route of
// another rule that fits a request it fits, unless an earlier route fits
// every such request; a tie is enough, as praxis then keeps config order.
// where that would take more than limit markers, shadows listed before the
// route tie those later routes instead, and pad returns the routes with them
func pad(routes []route, limit int) []route {
	byHost, hosts := hostIndex(routes)
	totals := make([]int, len(routes))
	for at := len(routes) - 1; at >= 0; at-- {
		current := &routes[at]
		total := current.constraints()
		var over []int
		// later routes that fit the same request are on a hostname that nests with this one
		for _, host := range hosts {
			meet, overlap := hostMeet(current.host, host)
			if !overlap {
				continue
			}
			positions := byHost[host]
			for next := len(positions) - 1; next >= 0 && positions[next] > at; next-- {
				later := &routes[positions[next]]
				if totals[positions[next]] <= total || later.unit == current.unit ||
					!later.headers.consistent(current.headers) || covered(routes, byHost, meet, at, later) {
					continue
				}
				if totals[positions[next]] > current.constraints()+limit {
					over = append(over, positions[next])
				} else {
					total = totals[positions[next]]
				}
			}
		}
		if len(over) > 0 {
			standIns := shadows(current, over, routes, totals, limit)
			routes = slices.Insert(routes, at, standIns...)
			totals = slices.Insert(totals, at, make([]int, len(standIns))...)
			byHost, hosts = hostIndex(routes)
			at += len(standIns)
			current = &routes[at]
		}
		totals[at] = total
		current.pad = total - current.constraints()
	}
	return routes
}

// hostIndex lists the positions of the routes on each hostname, and the
// hostnames in the order they first appear
func hostIndex(routes []route) (map[string][]int, []string) {
	byHost := map[string][]int{}
	var hosts []string
	for at := range routes {
		if _, seen := byHost[routes[at].host]; !seen {
			hosts = append(hosts, routes[at].host)
		}
		byHost[routes[at].host] = append(byHost[routes[at].host], at)
	}
	return byHost, hosts
}

// shadows stand in for the markers current would need past limit to tie the
// later routes over: each is current's rule on the hostname both fit, with
// both header sets, so it has at least the later route's constraints and wins
// the tie by coming first. one serves every later route whose requests with
// current it fits and that it ties within the limit. they are listed with the
// most constraints first, which keeps each within the limit itself
func shadows(current *route, over []int, routes []route, totals []int, limit int) []route {
	slices.SortFunc(over, func(left, right int) int {
		return cmp.Or(cmp.Compare(totals[left], totals[right]), cmp.Compare(left, right))
	})
	var made []route
	for _, at := range over {
		later := &routes[at]
		meet, _ := hostMeet(current.host, later.host)
		if slices.ContainsFunc(made, func(shadow route) bool {
			return hostCovers(shadow.host, meet) && shadow.headers.within(current.headers, later.headers) &&
				shadow.constraints()+limit >= totals[at]
		}) {
			continue
		}
		made = append(made, route{
			host: meet, path: current.path, headers: current.headers.union(later.headers), unit: current.unit, order: current.order,
		})
	}
	slices.SortStableFunc(made, func(left, right route) int { return cmp.Compare(right.constraints(), left.constraints()) })
	return made
}

// covered reports whether a route before routes[at] fits every request that
// routes[at] and later both fit, all of whose hostnames meet names
func covered(routes []route, byHost map[string][]int, meet string, at int, later *route) bool {
	for _, host := range hostAncestors(meet) {
		for _, earlier := range byHost[host] {
			if earlier >= at {
				break
			}
			if routes[earlier].headers.within(routes[at].headers, later.headers) {
				return true
			}
		}
	}
	return false
}
