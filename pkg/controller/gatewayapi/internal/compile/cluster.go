package compile

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"net/netip"
	"slices"

	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/ir"
)

const (
	// praxis limits, per cluster and per endpoint
	maxClusterEndpoints = 10000
	maxEndpointWeight   = 1000

	// a static response has to be in this range
	minStatus = 200
	maxStatus = 599

	maxPort = 65535
)

// a cluster may not be empty, so one that only answers or redirects gets an
// address that is never dialled: the filter scoped to it replies first
var placeholderEndpoint = netip.MustParseAddrPort("192.0.2.1:9")

// literal addresses praxis refuses as endpoints besides the ranges
var metadataAddresses = []netip.Addr{
	netip.MustParseAddr("100.100.100.200"),
	netip.MustParseAddr("fd00:ec2::254"),
	netip.MustParseAddr("fd00:ec2::23"),
	netip.MustParseAddr("fd20:ce::254"),
}

type endpoint struct {
	address netip.AddrPort
	weight  int
}

func (e endpoint) MarshalJSON() ([]byte, error) {
	if e.weight == 1 {
		return json.Marshal(e.address.String())
	}
	return json.Marshal(struct {
		Address string `json:"address"`
		Weight  int    `json:"weight"`
	}{Address: e.address.String(), Weight: e.weight})
}

func (u *unit) endpoints() ([]endpoint, error) {
	backend := &u.rule.Backend
	switch {
	case u.redirect() != nil:
		return []endpoint{{address: placeholderEndpoint, weight: 1}}, nil
	case backend.Status == 0 && len(backend.Groups) == 0:
		return nil, errors.New("backend has neither a status nor endpoints")
	case backend.Status == 0:
		return balance(backend.Groups)
	case backend.Status < minStatus || backend.Status > maxStatus:
		return nil, fmt.Errorf("backend status %d is outside %d to %d", backend.Status, minStatus, maxStatus)
	default:
		return []endpoint{{address: placeholderEndpoint, weight: 1}}, nil
	}
}

// balance gives each endpoint the sum, over the groups it is in, of the
// group's weight split evenly among the group's endpoints
func balance(groups []ir.EndpointGroup) ([]endpoint, error) {
	shares := map[netip.AddrPort]*big.Rat{}
	for at := range groups {
		members, err := groupMembers(&groups[at])
		if err != nil {
			return nil, fmt.Errorf("backend group %d: %w", at, err)
		}
		share := big.NewRat(int64(groups[at].Weight), int64(len(members)))
		for member := range members {
			if sum, found := shares[member]; found {
				sum.Add(sum, share)
			} else {
				shares[member] = new(big.Rat).Set(share)
			}
		}
	}
	if len(shares) > maxClusterEndpoints {
		return nil, unserved("%d endpoints, more than the %d Praxis allows in a cluster", len(shares), maxClusterEndpoints)
	}
	addresses := slices.SortedFunc(maps.Keys(shares), netip.AddrPort.Compare)
	ideal := make([]*big.Rat, 0, len(addresses))
	for _, address := range addresses {
		ideal = append(ideal, shares[address])
	}
	endpoints := make([]endpoint, 0, len(addresses))
	for at, weight := range weights(ideal) {
		endpoints = append(endpoints, endpoint{address: addresses[at], weight: weight})
	}
	return endpoints, nil
}

func groupMembers(group *ir.EndpointGroup) (map[netip.AddrPort]bool, error) {
	if group.Weight <= 0 || len(group.Endpoints) == 0 {
		return nil, errors.New("a backend group needs a positive weight and an endpoint")
	}
	members := make(map[netip.AddrPort]bool, len(group.Endpoints))
	for _, member := range group.Endpoints {
		address, err := netip.ParseAddr(member.Address)
		if err != nil || address.Zone() != "" {
			return nil, fmt.Errorf("endpoint address %q is not an IP literal", member.Address)
		}
		if member.Port < 1 || member.Port > maxPort {
			return nil, fmt.Errorf("endpoint port %d is out of range", member.Port)
		}
		// praxis compares addresses as text, so one address needs one spelling
		address = address.Unmap()
		if refused(address) {
			return nil, unserved("Praxis refuses to forward to %s", address)
		}
		members[netip.AddrPortFrom(address, uint16(member.Port))] = true
	}
	return members, nil
}

// refused mirrors the endpoint screening praxis applies at load
func refused(address netip.Addr) bool {
	return address.IsLoopback() || address.IsLinkLocalUnicast() || address.IsUnspecified() ||
		address.Is4() && address.As4()[0] == 0 || slices.Contains(metadataAddresses, address)
}

// weights are the smallest whole numbers in proportion to shares when they fit
// under the limit. otherwise the largest share takes each weight up to the
// limit in turn, the rest are rounded to scale, and the scale whose shares
// stray least in total wins, the smallest on a tie
func weights(shares []*big.Rat) []int {
	ideal := wholeNumbers(shares)
	largest := slices.MaxFunc(ideal, (*big.Int).Cmp)
	if largest.Cmp(big.NewInt(maxEndpointWeight)) <= 0 {
		exact := make([]int, 0, len(ideal))
		for _, value := range ideal {
			exact = append(exact, int(value.Int64()))
		}
		return exact
	}
	// endpoints with equal shares get equal weights, so work on distinct shares
	var values []*big.Int
	var counts []int64
	class := make([]int, len(ideal))
	seen := map[string]int{}
	for at, value := range ideal {
		known, found := seen[value.String()]
		if !found {
			known = len(values)
			seen[value.String()] = known
			values = append(values, value)
			counts = append(counts, 0)
		}
		counts[known]++
		class[at] = known
	}
	best := closest(values, counts, largest)
	scaled := make([]int, 0, len(ideal))
	for at := range ideal {
		scaled = append(scaled, best[class[at]])
	}
	return scaled
}

func wholeNumbers(shares []*big.Rat) []*big.Int {
	denominator := big.NewInt(1)
	for _, share := range shares {
		common := new(big.Int).GCD(nil, nil, denominator, share.Denom())
		denominator.Mul(denominator, new(big.Int).Div(share.Denom(), common))
	}
	whole := make([]*big.Int, 0, len(shares))
	divisor := new(big.Int)
	for _, share := range shares {
		value := new(big.Int).Div(denominator, share.Denom())
		value.Mul(value, share.Num())
		divisor.GCD(nil, nil, divisor, value)
		whole = append(whole, value)
	}
	for _, value := range whole {
		value.Div(value, divisor)
	}
	return whole
}

// closest returns a weight for each distinct ideal value; counts says how
// many endpoints have each
func closest(ideal []*big.Int, counts []int64, largest *big.Int) []int {
	idealSum := new(big.Int)
	for at, value := range ideal {
		idealSum.Add(idealSum, new(big.Int).Mul(value, big.NewInt(counts[at])))
	}
	var best []int
	bestMiss, bestSum := new(big.Int), new(big.Int)
	for scale := int64(1); scale <= maxEndpointWeight; scale++ {
		candidate := make([]int, 0, len(ideal))
		sum := new(big.Int)
		for at, value := range ideal {
			// round value * scale / largest to the nearest whole number
			weight := new(big.Int).Mul(value, big.NewInt(scale))
			weight.Lsh(weight, 1).Add(weight, largest).Div(weight, new(big.Int).Lsh(largest, 1))
			if weight.Sign() == 0 {
				weight.SetInt64(1)
			}
			candidate = append(candidate, int(weight.Int64()))
			sum.Add(sum, weight.Mul(weight, big.NewInt(counts[at])))
		}
		// the shares stray by miss / (sum * idealSum) in total
		miss := new(big.Int)
		for at, value := range ideal {
			gap := new(big.Int).Mul(big.NewInt(int64(candidate[at])), idealSum)
			gap.Sub(gap, new(big.Int).Mul(value, sum))
			miss.Add(miss, gap.Abs(gap).Mul(gap, big.NewInt(counts[at])))
		}
		if best == nil || new(big.Int).Mul(miss, bestSum).Cmp(new(big.Int).Mul(bestMiss, sum)) < 0 {
			best, bestMiss, bestSum = candidate, miss, sum
		}
	}
	return best
}
