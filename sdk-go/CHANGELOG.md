# Changelog

## Unreleased

### Changed (breaking)

- `CreateEndpointParams.Enabled` is now `*bool` instead of `bool`.
  A nil pointer means "not specified" and the server creates the
  endpoint enabled; an explicit `false` creates it disabled with
  `disabled_at` stamped.

  Migration:
  - Replace `Enabled: true` with `Enabled: relay.Bool(true)`.
  - Replace `Enabled: false` with `Enabled: relay.Bool(false)`.
  - Omit the field (or set it to `nil`) to use the server default.

  This aligns `CreateEndpointParams.Enabled` with
  `UpdateEndpointParams.Enabled`, which was already `*bool`. A `Bool`
  helper is provided in the `relay` package.
