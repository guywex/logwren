// Package pricing estimates what the received telemetry would cost at Datadog.
package pricing

// Datadog list prices in US dollars, billed annually, from
// https://www.datadoghq.com/pricing/list/ as read on 2026-12-31.
//
// Only charges that depend on volume are included. Datadog also charges per
// host (from $15 a month for infrastructure and $31 for APM), and includes some
// spans with each APM host, but logwren cannot know the number of hosts.
const (
	logIngestPerGB      = 0.10
	logIndexPerMillion  = 1.27 // 7-day retention
	spanIndexPerMillion = 1.27 // 7-day retention
	bytesPerGB          = 1e9
	HoursPerMonth       = 730
	Source              = "https://www.datadoghq.com/pricing/list/"
	AsOf                = "2026-12-31"
)

// Item is one line of an estimate.
type Item struct {
	Label    string  `json:"label"`
	Quantity float64 `json:"quantity"`
	Unit     string  `json:"unit"`
	Rate     float64 `json:"rate"`
	Cost     float64 `json:"cost"`
}

// Estimate prices a volume of telemetry. Only log bytes are charged for.
func Estimate(logEvents, logBytes, spanEvents float64) (total float64, items []Item) {
	items = []Item{
		{Label: "Log ingestion", Quantity: logBytes / bytesPerGB, Unit: "GB", Rate: logIngestPerGB},
		{Label: "Log indexing, 7 days", Quantity: logEvents / 1e6, Unit: "million events", Rate: logIndexPerMillion},
		{Label: "Span indexing, 7 days", Quantity: spanEvents / 1e6, Unit: "million spans", Rate: spanIndexPerMillion},
	}
	for i := range items {
		items[i].Cost = items[i].Quantity * items[i].Rate
		total += items[i].Cost
	}
	return total, items
}
