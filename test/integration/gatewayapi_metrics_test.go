package integration

import (
	"regexp"
	"strconv"

	. "github.com/onsi/gomega"
)

// counterValue reads one series of a counter from a scraped body. A series
// that has counted nothing yet is not exposed, and reads as zero.
func counterValue(body, series string) float64 {
	match := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(series) + ` ([0-9.e+-]+)$`).FindStringSubmatch(body)
	if match == nil {
		return 0
	}
	value, err := strconv.ParseFloat(match[1], 64)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	return value
}
