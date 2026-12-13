---
title: United
---

United is a multitenant [Terraform HTTP backend](https://developer.hashicorp.com/terraform/language/backend/http) for teams that run [Atlantis](https://www.runatlantis.io/). One embedded [PocketBase](https://pocketbase.io/) process owns group authentication, encrypted and versioned Terraform state, lock leases, audit, cleanup, and telemetry.

United is being replatformed from a Gin/S3/Redis service. Slice 1 boots PocketBase, applies the domain migrations, and serves `/api` only; the Terraform `/state` routes and the S3 storage adapter arrive with the data plane in Slice 2. Until then, this branch is not a drop-in replacement for v0.1.x.

{{< cards >}}
  {{< card link="/how-to" title="How-to guides" subtitle="Do one task: run United locally, configure the two secrets, or use the offline commands." >}}
  {{< card link="/reference" title="Reference" subtitle="The environment variables and the HTTP surface United serves." >}}
  {{< card link="/explanation" title="Explanation" subtitle="Why one embedded PocketBase process, and how the replatform is sequenced." >}}
  {{< card link="/tutorials" title="Tutorials" subtitle="Guided end-to-end lessons, starting when the state routes return." >}}
{{< /cards >}}

## Where to start

- New to the deployment model? Read [Architecture](/explanation/architecture/).
- Need to start a server? Follow [Run United locally](/how-to/run-locally/).
- Looking up a setting? See [Configuration](/reference/configuration/).
