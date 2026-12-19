package compile

import (
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/ir"
)

func describeEndpoints(endpoints []endpoint) []string {
	lines := make([]string, 0, len(endpoints))
	for _, member := range endpoints {
		lines = append(lines, fmt.Sprintf("%s=%d", member.address, member.weight))
	}
	return lines
}

func TestBalance(t *testing.T) {
	t.Parallel()

	thousand := make([]string, 0, 1000)
	wantThousand := append(make([]string, 0, 1001), "10.0.0.1:8080=714")
	for number := range 1000 {
		thousand = append(thousand, fmt.Sprintf("10.9.%d.%d", number/250, number%250))
		wantThousand = append(wantThousand, fmt.Sprintf("10.9.%d.%d:8080=1", number/250, number%250))
	}

	tests := []struct {
		name   string
		groups []ir.EndpointGroup
		want   []string
	}{
		{
			name:   "one group shares evenly",
			groups: []ir.EndpointGroup{group(7, "10.0.0.1", "10.0.0.2", "10.0.0.3")},
			want:   []string{"10.0.0.1:8080=1", "10.0.0.2:8080=1", "10.0.0.3:8080=1"},
		},
		{
			name:   "equal groups of unequal size",
			groups: []ir.EndpointGroup{group(1, "10.0.0.1"), group(1, "10.0.1.1", "10.0.1.2", "10.0.1.3")},
			want:   []string{"10.0.0.1:8080=3", "10.0.1.1:8080=1", "10.0.1.2:8080=1", "10.0.1.3:8080=1"},
		},
		{
			name:   "ninety to ten over two endpoints and one",
			groups: []ir.EndpointGroup{group(90, "10.0.0.1", "10.0.0.2"), group(10, "10.0.1.1")},
			want:   []string{"10.0.0.1:8080=9", "10.0.0.2:8080=9", "10.0.1.1:8080=2"},
		},
		{
			name:   "weights are reduced",
			groups: []ir.EndpointGroup{group(1000000, "10.0.0.1"), group(500000, "10.0.1.1")},
			want:   []string{"10.0.0.1:8080=2", "10.0.1.1:8080=1"},
		},
		{
			name:   "an endpoint in two groups gets the share of both",
			groups: []ir.EndpointGroup{group(1, "10.0.0.1", "10.0.0.2"), group(1, "10.0.0.2", "10.0.0.3")},
			want:   []string{"10.0.0.1:8080=1", "10.0.0.2:8080=2", "10.0.0.3:8080=1"},
		},
		{
			name:   "one group twice",
			groups: []ir.EndpointGroup{group(2, "10.0.0.1", "10.0.0.2"), group(3, "10.0.0.2", "10.0.0.1")},
			want:   []string{"10.0.0.1:8080=1", "10.0.0.2:8080=1"},
		},
		{
			name:   "an endpoint listed twice in a group counts once",
			groups: []ir.EndpointGroup{group(1, "10.0.0.1", "10.0.0.1", "10.0.0.2")},
			want:   []string{"10.0.0.1:8080=1", "10.0.0.2:8080=1"},
		},
		{
			name:   "one address in two spellings is one endpoint",
			groups: []ir.EndpointGroup{group(1, "::ffff:10.0.0.1"), group(3, "10.0.0.1", "10.0.0.2")},
			want:   []string{"10.0.0.1:8080=5", "10.0.0.2:8080=3"},
		},
		{
			name: "ports tell endpoints apart",
			groups: []ir.EndpointGroup{{Weight: 1, Endpoints: []ir.Endpoint{
				{Address: "10.0.0.1", Port: 9090}, {Address: "10.0.0.1", Port: 8080},
			}}},
			want: []string{"10.0.0.1:8080=1", "10.0.0.1:9090=1"},
		},
		{
			name:   "ipv6 after ipv4, in address order",
			groups: []ir.EndpointGroup{group(1, "fd00::2", "10.0.0.9", "fd00::1", "FD00:0:0::3")},
			want:   []string{"10.0.0.9:8080=1", "[fd00::1]:8080=1", "[fd00::2]:8080=1", "[fd00::3]:8080=1"},
		},
		{
			name:   "the largest weight praxis takes is exact",
			groups: []ir.EndpointGroup{group(1000, "10.0.0.1"), group(1, "10.0.1.1")},
			want:   []string{"10.0.0.1:8080=1000", "10.0.1.1:8080=1"},
		},
		{
			name:   "a wider spread is as close as the limit allows",
			groups: []ir.EndpointGroup{group(999999, "10.0.0.1"), group(1, "10.0.1.1")},
			want:   []string{"10.0.0.1:8080=1000", "10.0.1.1:8080=1"},
		},
		{
			// the thousand are due 58.33% of requests. the whole numbers are
			// 5000 and 7; scaling 5000 to the limit rounds 1.4 to 1 and
			// leaves them 50%, where 714 to 1 gives them 58.34%
			name:   "the scale is chosen for the shares, not for the largest weight",
			groups: []ir.EndpointGroup{group(5, "10.0.0.1"), group(7, thousand...)},
			want:   wantThousand,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			endpoints, err := balance(tt.groups)
			if err != nil {
				t.Fatalf("balance: %v", err)
			}

			if got := describeEndpoints(endpoints); !slices.Equal(got, tt.want) {
				t.Errorf("endpoints %v, want %v", got, tt.want)
			}
		})
	}
}

func TestBalanceRefusesWhatPraxisRefuses(t *testing.T) {
	t.Parallel()

	refusedAddresses := []string{
		"127.0.0.1", "127.9.9.9", "::1", "::ffff:127.0.0.1", "0.0.0.0", "0.1.2.3", "::", "169.254.0.1", "169.254.169.254",
		"fe80::1", "100.100.100.200", "fd00:ec2::254", "fd00:ec2::23", "fd20:ce::254",
	}
	for _, address := range refusedAddresses {
		_, err := balance([]ir.EndpointGroup{group(1, "10.0.0.1", address)})
		var refusal *unservedError
		if !errors.As(err, &refusal) || !strings.HasPrefix(refusal.message, "Praxis refuses to forward to ") {
			t.Errorf("%s: got %v, want a refusal", address, err)
		}
	}
	// private, shared and documentation ranges are fine
	for _, address := range []string{"10.0.0.1", "172.16.0.1", "192.168.1.1", "100.64.0.1", "192.0.2.1", "fd00::1", "2001:db8::1", "8.8.8.8"} {
		if _, err := balance([]ir.EndpointGroup{group(1, address)}); err != nil {
			t.Errorf("%s: %v", address, err)
		}
	}
}

// single-endpoint groups ask for their own weights, so the answer is known:
// the weights over their common divisor when that fits, else something no
// further from the shares than plain scaling to the limit
func TestBalanceProperties(t *testing.T) {
	t.Parallel()

	rng := rand.New(rand.NewPCG(7, 7)) //nolint:gosec // a reproducible test needs a seeded generator
	for range 2000 {
		groups := make([]ir.EndpointGroup, 0, 6)
		asked := make([]int, 0, 6)
		limit := []int32{10, 1000, 100000}[rng.IntN(3)]
		for member := range 1 + rng.IntN(6) {
			weight := 1 + rng.Int32N(limit)
			asked = append(asked, int(weight))
			groups = append(groups, group(weight, fmt.Sprintf("10.0.0.%d", member+1)))
		}
		endpoints, err := balance(groups)
		if err != nil {
			t.Fatalf("%v: %v", asked, err)
		}
		got := make([]int, 0, len(endpoints))
		for _, member := range endpoints {
			got = append(got, member.weight)
			if member.weight < 1 || member.weight > maxEndpointWeight {
				t.Fatalf("%v: weight %d", asked, member.weight)
			}
		}
		divisor := 0
		for _, weight := range asked {
			divisor = gcd(divisor, weight)
		}
		if slices.Max(asked)/divisor <= maxEndpointWeight {
			for at, weight := range asked {
				if got[at] != weight/divisor {
					t.Fatalf("asked %v, got %v, want them over %d", asked, got, divisor)
				}
			}
			continue
		}
		plain := make([]int, 0, len(asked))
		for _, weight := range asked {
			plain = append(plain, max(1, int(math.Round(float64(weight)*maxEndpointWeight/float64(slices.Max(asked))))))
		}
		if deviation(asked, got) > deviation(asked, plain)+1e-12 {
			t.Fatalf("asked %v, got %v, which strays further than plain scaling %v", asked, got, plain)
		}
	}
}

func gcd(left, right int) int {
	for right != 0 {
		left, right = right, left%right
	}
	return left
}

// deviation is the total distance between the shares asked for and those given
func deviation(asked, given []int) float64 {
	askedSum, givenSum := 0, 0
	for at := range asked {
		askedSum += asked[at]
		givenSum += given[at]
	}
	total := 0.0
	for at := range asked {
		total += math.Abs(float64(asked[at])/float64(askedSum) - float64(given[at])/float64(givenSum))
	}
	return total
}

func TestClusterName(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		source ir.RuleSource
		want   string
	}{
		{
			name:   "namespace, name, index and a hash of the three",
			source: ir.RuleSource{Namespace: "default", Name: "web", Index: 0},
			want:   "default-web-0-0a3a5ad91ce7",
		},
		{
			name:   "dots become hyphens",
			source: ir.RuleSource{Namespace: "team-a", Name: "shop.example.com", Index: 12},
			want:   "team-a-shop-example-com-12-c16be559a6f6",
		},
		{
			name:   "long names are cut to fit the tag",
			source: ir.RuleSource{Namespace: strings.Repeat("n", 63), Name: strings.Repeat("r", 253), Index: 7},
			want:   strings.Repeat("n", 51) + "-f1277036f6f7",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := clusterName(tt.source); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}

	t.Run("sources that read the same differ", func(t *testing.T) {
		t.Parallel()

		left := clusterName(ir.RuleSource{Namespace: "a-b", Name: "c"})
		right := clusterName(ir.RuleSource{Namespace: "a", Name: "b-c"})
		if left == right || unhashed(left) != unhashed(right) {
			t.Errorf("got %q and %q, want names alike but for the hash", left, right)
		}
	})

	t.Run("any source gives a name praxis takes as a name and as a tag", func(t *testing.T) {
		t.Parallel()

		sources := []ir.RuleSource{
			{}, {Namespace: "-", Name: "-"}, {Namespace: "UPPER", Name: "Mixed.Case"}, {Namespace: "ünï", Name: "cödé", Index: 3},
			{Namespace: strings.Repeat("-", 80), Name: "x"}, {Namespace: "a", Name: strings.Repeat("b-", 40), Index: 123456789},
		}
		for _, source := range sources {
			name := clusterName(source)
			if !tagPattern.MatchString(name) || !praxisNamePattern.MatchString(name) || len(name) > maxTag {
				t.Errorf("%+v: name %q", source, name)
			}
		}
	})
}
