# storageplane 1.2 release notes

Changes in 1.2.0 so far (tickets #90, #92, #94, #95).

## Behaviour changes

- **Dev mode guards the admin listener (#95).** With `-dev`, the admin listener (healthz and
  metrics) refuses with 403 a non-loopback `Host` and any request with an `Origin` header, as
  the client listener does. Without `-dev` nothing changes.

## Tests

- **Reserved names and unknown remote (#90).** An integration test runs the gateway over a real
  rclone upstream (rclone is behind the gateway, not a client of it): a probe-prefix name and a
  `.rclonelink` name (put, mkdir, mv) are refused with 400 and nothing is created upstream; an
  unknown remote and a not-granted remote answer the identical 403. The e2e script checks the
  same refusals with curl through the proxy, that the listing shows no reserved name, and that
  both 403 statuses are real.
- **Coverage of two deferred branches (#92).** An unparsable upstream `Last-Modified` is omitted
  without an error, and the router's in-flight acquire fallback (a route registered without the
  slot wrapper never leaks a slot) is covered.
- **Dev-mode reload (#94).** A real dev-mode reload keeps the guard and the fixed dev identity.
