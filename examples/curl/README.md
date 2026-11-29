# curl Example

Uses `curl` to test the ScaleODM NodeODM-compatible API.

- Run with `just example-curl`. This processes the `freetown-mini` optical
  photos.
- For thermal, run `just example-curl freetown-thermal thermal` (660 DJI
  thermal photos, about 1 GB).
- If `examples/curl/<dataset>-boundary.geojson` exists, it is sent as the
  `boundary` option to clip output to the site. The Freetown thermal boundary
  is the photo positions' bounding box plus 25 m.
- The recipe starts the local test dependencies, seeds example imagery into S3,
  creates a task with `POST /task/new`, polls `GET /task/{uuid}/info`, and then
  calls the list, info, output, and download endpoints.
