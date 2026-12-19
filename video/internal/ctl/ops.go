package ctl

import "sort"

// Access classes of API operations, as the spec's security declares them.
const (
	classPublic = "public" // security: []
	classUser   = "user"   // bearerAuth
	classAdmin  = "admin"  // adminAuth, x-mediavault-admin
)

// operation is one row of an API's operation table. TestOperationsMatchSpec
// keeps the tables in step with api/video.yaml and the core API's
// core.yaml, so `check access` covers every route.
type operation struct {
	id, method, path, class string
	body                    bool   // has a JSON request body
	query                   string // query needed to get past parameter binding
	payload                 string // the JSON body to send ("{}" when empty)
	// base is the API's path ("" is the video API's /api/v1).
	base string
}

func (o operation) url(server string) string {
	b := o.base
	if b == "" {
		b = "/api/v1"
	}
	return server + b + o.path
}

// coreOperations are the core API's (sign-in, the account and its devices).
var coreOperations = []operation{
	{id: "getServerInfo", method: "GET", path: "/server", class: classPublic},
	{id: "startOidcSignIn", method: "POST", path: "/auth/oidc/start", class: classPublic, body: true},
	{id: "oidcCallback", method: "GET", path: "/auth/oidc/callback", class: classPublic},
	{id: "exchangeOidcCode", method: "POST", path: "/auth/oidc/exchange", class: classPublic, body: true},
	{id: "refreshTokens", method: "POST", path: "/auth/refresh", class: classPublic, body: true},
	{id: "signOut", method: "POST", path: "/auth/sign-out", class: classUser},
	{id: "startEmailSignIn", method: "POST", path: "/auth/email/start", class: classPublic, body: true},
	{id: "verifyEmailSignIn", method: "POST", path: "/auth/email/verify", class: classPublic, body: true},
	{id: "startPasskeySignIn", method: "POST", path: "/auth/passkey/start", class: classPublic},
	{id: "finishPasskeySignIn", method: "POST", path: "/auth/passkey/finish", class: classPublic, body: true},
	{id: "startPasskeyRegistration", method: "POST", path: "/auth/passkeys/register/start", class: classUser},
	{id: "finishPasskeyRegistration", method: "POST", path: "/auth/passkeys/register/finish", class: classUser, body: true},
	{id: "listMyPasskeys", method: "GET", path: "/auth/passkeys", class: classUser},
	{id: "updateMyPasskey", method: "PATCH", path: "/auth/passkeys/{passkey_id}", class: classUser, body: true},
	{id: "deleteMyPasskey", method: "DELETE", path: "/auth/passkeys/{passkey_id}", class: classUser},
	{id: "startPairing", method: "POST", path: "/auth/pair/start", class: classPublic, body: true},
	{id: "pollPairing", method: "POST", path: "/auth/pair/poll", class: classPublic, body: true},
	{id: "lookupPairing", method: "POST", path: "/auth/pair/lookup", class: classUser, body: true},
	{id: "approvePairing", method: "POST", path: "/auth/pair/approve", class: classUser, body: true},
	{id: "denyPairing", method: "POST", path: "/auth/pair/deny", class: classUser, body: true},
	{id: "getMe", method: "GET", path: "/me", class: classUser},
	{id: "listMyDevices", method: "GET", path: "/me/devices", class: classUser},
	{id: "deleteMyDevice", method: "DELETE", path: "/me/devices/{device_id}", class: classUser},
	{id: "claimSetup", method: "POST", path: "/setup/claim", class: classUser, body: true},
	{id: "listLibraries", method: "GET", path: "/libraries", class: classUser},
	{id: "createLibrary", method: "POST", path: "/libraries", class: classUser, body: true},
	{id: "getLibrary", method: "GET", path: "/libraries/{library_id}", class: classUser},
	{id: "updateLibrary", method: "PATCH", path: "/libraries/{library_id}", class: classUser, body: true},
	{id: "deleteLibrary", method: "DELETE", path: "/libraries/{library_id}", class: classUser},
	{id: "listShares", method: "GET", path: "/shares", class: classUser},
	{id: "createShare", method: "POST", path: "/shares", class: classUser, body: true},
	{id: "getShare", method: "GET", path: "/shares/{share_id}", class: classUser},
	{id: "updateShare", method: "PATCH", path: "/shares/{share_id}", class: classUser, body: true},
	{id: "revokeShare", method: "DELETE", path: "/shares/{share_id}", class: classUser},
	{id: "listSharedWithMe", method: "GET", path: "/me/shared-with-me", class: classUser},
	{id: "getMyAccess", method: "GET", path: "/me/access", class: classUser},
	{id: "listShareRecipients", method: "GET", path: "/share-recipients", class: classUser},
	{id: "createSearchPass", method: "POST", path: "/search-passes", class: classUser, body: true},
	{id: "listKeptObjects", method: "POST", path: "/objects/kept", class: classUser, body: true},
	{id: "getPublication", method: "GET", path: "/publications/{publication_id}", class: classUser},
	{id: "getCoreStream", method: "GET", path: "/streams/{ticket}", class: classPublic},
	{id: "listEdges", method: "GET", path: "/admin/edges", class: classAdmin},
	{id: "createEdge", method: "POST", path: "/admin/edges", class: classAdmin, body: true},
	{id: "getEdge", method: "GET", path: "/admin/edges/{edge_id}", class: classAdmin},
	{id: "updateEdge", method: "PATCH", path: "/admin/edges/{edge_id}", class: classAdmin, body: true},
	{id: "deleteEdge", method: "DELETE", path: "/admin/edges/{edge_id}", class: classAdmin},
	{id: "createEdgeEnrolmentCode", method: "POST", path: "/admin/edges/{edge_id}/enrolment-code", class: classAdmin},
	{id: "getEdgePolicyAdmin", method: "GET", path: "/admin/edges/{edge_id}/policy", class: classAdmin},
	{id: "putEdgePolicy", method: "PUT", path: "/admin/edges/{edge_id}/policy", class: classAdmin, body: true},
	{id: "purgeEdge", method: "POST", path: "/admin/edges/{edge_id}/purge", class: classAdmin},
	{id: "rebuildEdgeSearch", method: "POST", path: "/admin/edges/{edge_id}/search/{service}/rebuild", class: classAdmin},
	{id: "dropEdgeSearch", method: "DELETE", path: "/admin/edges/{edge_id}/search/{service}", class: classAdmin},
}

// operations are every route `check access` walks.
var operations = append(withBase(coreOperations, coreBase), videoOperations...)

func withBase(ops []operation, base string) []operation {
	out := make([]operation, len(ops))
	for i, o := range ops {
		o.base = base
		out[i] = o
	}
	return out
}

// videoOperations are the video API's.
var videoOperations = []operation{
	{id: "getHealth", method: "GET", path: "/healthz", class: classPublic},
	{id: "getServerInfo", method: "GET", path: "/server", class: classPublic},
	{id: "getHome", method: "GET", path: "/home", class: classUser},
	{id: "listLibraries", method: "GET", path: "/libraries", class: classUser},
	{id: "getLibrary", method: "GET", path: "/libraries/{library_id}", class: classUser},
	{id: "listItems", method: "GET", path: "/items", class: classUser},
	{id: "getItem", method: "GET", path: "/items/{item_id}", class: classUser},
	{id: "listItemChildren", method: "GET", path: "/items/{item_id}/children", class: classUser},
	{id: "listSeriesEpisodes", method: "GET", path: "/items/{item_id}/episodes", class: classUser},
	{id: "markPlayed", method: "PUT", path: "/items/{item_id}/played", class: classUser, body: true},
	{id: "markUnplayed", method: "DELETE", path: "/items/{item_id}/played", class: classUser, body: true},
	{id: "addFavourite", method: "PUT", path: "/items/{item_id}/favourite", class: classUser},
	{id: "removeFavourite", method: "DELETE", path: "/items/{item_id}/favourite", class: classUser},
	{id: "listPeople", method: "GET", path: "/people", class: classUser},
	{id: "getPerson", method: "GET", path: "/people/{person_id}", class: classUser},
	{id: "listGenres", method: "GET", path: "/genres", class: classUser},
	{id: "listStudios", method: "GET", path: "/studios", class: classUser},
	{id: "search", method: "GET", path: "/search", class: classUser, query: "q=mediavaultctl"},
	{id: "getArtwork", method: "GET", path: "/artwork/{artwork_id}/{size}", class: classUser},
	{id: "resolveArtworkObjects", method: "POST", path: "/artwork/objects", class: classUser, body: true},
	{id: "setItemProgress", method: "PUT", path: "/items/{item_id}/progress", class: classUser, body: true},
	{id: "createPlaySession", method: "POST", path: "/playback/sessions", class: classUser, body: true},
	{id: "listPlaySessions", method: "GET", path: "/playback/sessions", class: classUser},
	{id: "getPlaySession", method: "GET", path: "/playback/sessions/{play_session_id}", class: classUser},
	{id: "stopPlaySession", method: "DELETE", path: "/playback/sessions/{play_session_id}", class: classUser, body: true},
	{id: "reportProgress", method: "POST", path: "/playback/sessions/{play_session_id}/progress", class: classUser, body: true},
	{id: "getDownloadOptions", method: "POST", path: "/downloads/options", class: classUser, body: true},
	{id: "createDownload", method: "POST", path: "/downloads", class: classUser, body: true},
	{id: "listDownloads", method: "GET", path: "/downloads", class: classUser},
	{id: "getDownload", method: "GET", path: "/downloads/{download_id}", class: classUser},
	{id: "deleteDownload", method: "DELETE", path: "/downloads/{download_id}", class: classUser},
	{id: "renewDownload", method: "POST", path: "/downloads/{download_id}/renew", class: classUser},
	{id: "streamEvents", method: "GET", path: "/events", class: classUser},
	{id: "adminGetStatus", method: "GET", path: "/admin/status", class: classAdmin},
	{id: "adminListUsers", method: "GET", path: "/admin/users", class: classAdmin},
	{id: "adminCreateUser", method: "POST", path: "/admin/users", class: classAdmin, body: true},
	{id: "adminGetUser", method: "GET", path: "/admin/users/{user_id}", class: classAdmin},
	{id: "adminUpdateUser", method: "PATCH", path: "/admin/users/{user_id}", class: classAdmin, body: true},
	{id: "adminDeleteUser", method: "DELETE", path: "/admin/users/{user_id}", class: classAdmin},
	{id: "adminSetUserLibraries", method: "PUT", path: "/admin/users/{user_id}/libraries", class: classAdmin, body: true},
	{id: "adminListUserDevices", method: "GET", path: "/admin/users/{user_id}/devices", class: classAdmin},
	{id: "adminDeleteDevice", method: "DELETE", path: "/admin/devices/{device_id}", class: classAdmin},
	{id: "adminListLibraries", method: "GET", path: "/admin/libraries", class: classAdmin},
	{id: "adminCreateLibrary", method: "POST", path: "/admin/libraries", class: classAdmin, body: true},
	{id: "adminGetLibrary", method: "GET", path: "/admin/libraries/{library_id}", class: classAdmin},
	{id: "adminUpdateLibrary", method: "PATCH", path: "/admin/libraries/{library_id}", class: classAdmin, body: true},
	{id: "adminDeleteLibrary", method: "DELETE", path: "/admin/libraries/{library_id}", class: classAdmin},
	{id: "adminListMediaRoots", method: "GET", path: "/admin/media-roots", class: classAdmin},
	{id: "adminListMediaRootDirectories", method: "GET", path: "/admin/media-roots/{root}/directories", class: classAdmin},
	{id: "adminStartScan", method: "POST", path: "/admin/libraries/{library_id}/scans", class: classAdmin, body: true},
	{id: "adminListScans", method: "GET", path: "/admin/scans", class: classAdmin},
	{id: "adminGetScan", method: "GET", path: "/admin/scans/{scan_id}", class: classAdmin},
	{id: "adminListScanEntries", method: "GET", path: "/admin/scans/{scan_id}/entries", class: classAdmin},
	{id: "adminCancelScan", method: "POST", path: "/admin/scans/{scan_id}/cancel", class: classAdmin},
	{id: "adminListSearchIndexes", method: "GET", path: "/admin/search-indexes", class: classAdmin},
	{id: "adminRebuildSearchIndex", method: "POST", path: "/admin/search-indexes/{index}/rebuild", class: classAdmin},
}

func sortedStrings(s []string) []string {
	sort.Strings(s)
	return s
}
