# core/edge

The contract between the core and its edge node: no I/O, standard library
only. The core (`core/edgecore`) and the edge (`core/edgenode`) both read
these types, so they agree on every value and every byte. The wire specs
are `core/api/edge.yaml` (the link, `/edge/v1`) and `core/api/core.yaml`
(what apps and the console call).

## Policy (`policy.go`)

One JSON document per edge (`EdgePolicy` in both specs), edited by an
admin, with a new `revision` on every change. `DecodePolicy` is strict (an
unknown member or data after the document is refused) and `Validate`
reports every problem at once, each naming its field by JSON path
(`services.video.on_miss`, `placements[3].tier`).

Rules beyond the enumerations:
- A missing service, and the default policy (`Default`: what a newly
  enrolled edge gets), is `off`; the default also has no placements, so
  enabling an edge alone passes and places nothing.
- `off` takes only `mode`. `web` takes only `mode`, `off` or `pass`.
- `on_miss`, `artwork` and `hot_max_bytes` only under `serve`; `index`
  only with `search: edge`; `upload` not on `podcasts` (feeds).
- `hot_max_bytes` at most `hot.max_bytes`; every number at least 0.
- At most 1000 placements, ids unique, no two placing the same thing in
  the same tier. A placement of a service that is not `serve` is kept
  but holds nothing.
- Defaults (`Policy.Service` fills them in): `search: core`, `index: all`
  (with `search: edge`), `upload: pass`, and under `serve`
  `on_miss: fetch`, `artwork: placed`.
