package edge

// Domain-separation labels: each MAC input starts with one, so a value
// made for one purpose never verifies for another, whatever the key. The
// keys themselves are derived by the caller under its own labels.
// Every label lives here; TestLabelsAreDistinct refuses a repeat.
const (
	labelTicketEdgeMAC = "MediaVault edge v1 ticket edge-mac"
	labelTicketCoreMAC = "MediaVault edge v1 ticket core-mac"
	labelSearchPassMAC = "MediaVault edge v1 search-pass mac"
)

// labels lists every label for the distinctness test.
var labels = []string{labelTicketEdgeMAC, labelTicketCoreMAC, labelSearchPassMAC}
