# Security Policy

## Reporting a vulnerability

Report a vulnerability privately through GitHub: open the repository's
**Security** tab and choose **Report a vulnerability**
(<https://github.com/moznion/go-sqletch/security/advisories/new>).
Do not open a public issue or pull request for it.

Include what is needed to reproduce the problem: the sqletch version or
commit, the dialect and database version, and the smallest schema,
template and `sqletch.yaml` that show it.

## Supported versions

Fixes are made on `main` and shipped in the next release. Only the
latest release is supported.

## What counts as a vulnerability

The scope is defined in the specification
([`docs/spec.md`, "Threat model / trust boundary"](docs/spec.md#threat-model--trust-boundary)).
In short:

- **In scope, whoever wrote the input**
  - Soundness: generated code that runs a query shape sqletch did not
    verify, treats a nullable value as non-null, or drops or misplaces a
    cross-query policy condition.
  - Effects outside the project: reading or writing files outside the
    project directory, sending credentials or data to a host the user
    did not choose, running code or SQL the user did not ask for.
- **Out of scope**
  - A `sqletch.yaml`, template or schema file that makes sqletch slow or
    makes it run out of memory. These files are first-party input, like
    a build script; this is a known limitation.
