---
title: Environment
description: Everything you need to know about a Goal's environment — the VM, developer toolchain, networking, and credentials.
group: Platform
---

A Goal's environment is where Telos turns it into running software.

## Overview

Each Goal gets its own persistent VM that runs a lightweight Kubernetes cluster.

The Telos agent harness lives inside this VM and has access to a full `git` repository, developer toolchain, and permissions to launch and manage services (inside the VM). This lets the agent own the full build, test, and deploy lifecycle.

## Toolchain

Any agent's capability is bounded by the tools it can use. Every Telos Cloud environment includes the tools below, packaged with [Nix](https://nixos.org) for hermetic, consistent deployments.

| Capability | Included tools |
|---|---|
| Languages and builds | Python 3.12, Node.js 22, npm/npx, Clang 21, Bazel 7, Bazelisk |
| Source control | Git |
| Infrastructure | Kubernetes CLI (`kubectl`), Helm, OpenTofu (`tofu`) |
| Browser testing | Playwright, Chromium |
| Databases and services | PostgreSQL (`psql`, `pg_dump`, `pg_restore`), Redis (`redis-cli`), MongoDB (`mongosh`, import/export and backup tools), Kafka command-line tools, ClickHouse (`clickhouse-client`, `clickhouse-local`) |
| Observability | Loki CLI (`logcli`), Prometheus, Alertmanager CLI (`amtool`) |
| Network and process diagnostics | `curl`, `dig`, `nslookup`, `nc`, `openssl`, `ip`, `ss`, `tcpdump`, `ps`, `top`, `strace` |
| Data processing and file inspection | `jq`, `yq`, `grep`, `sed`, `gawk`, `diff`, `find`, `file`, `tree`, `less` |
| Secrets management | OpenBao CLI (`bao`), Vault CLI (`vault`) |

## Networking

Telos follows a strict networking model, with limited egress by default.

### Egress

By default, Telos allows a limited set of egress points out of a Goal's environment:

| Ecosystem | Description | Hostnames |
|---|---|---|
| Docker Hub | Download public container images | `auth.docker.io`, `registry-1.docker.io`, `production.cloudfront.docker.com` |
| PyPI | Download Python packages | `pypi.org`, `files.pythonhosted.org` |
| npm | Download `npm` packages | `registry.npmjs.org` |

Access is limited to the read-only HTTPS methods and paths needed for these downloads — it does not allow arbitrary requests to these hosts.

For most real-world use cases, this is insufficient, so Telos also supports configuring additional outbound HTTPS access in your Goal's YAML [frontmatter](goals.md#frontmatter), for example:

```yaml
---
name: a-noble-goal
version: 0.1.0
network:
  - host: public.example.com
  - host: api.example.com
    credential: example-api-key
    methods: [GET]
    paths: ["/reports/*"]
---
```

Each entry in `network` specifies a host and optionally restricts HTTP methods and URL paths on that host. A host without `methods` or `paths` allows traffic via all methods and all paths.

For a new Goal, if you want to retain the default-deny egress behavior for Telos, either don't define `network` or set `network: []`. Doing so will still keep the defaults (Docker Hub, PyPI, npm).

## Credentials

It is also possible to securely inject credentials to outbound requests from the Telos runtime. The workflow for this is as follows:

1. Create a credential on the [web dashboard](https://usetelos.ai/workspace?tab=credentials). A credential is a name plus one or more keys, each sent in an HTTP header that you choose.
2. List defined credentials' names locally via `telos config`.
3. Add the credential's destination host to `network` in your Goal's frontmatter.
4. Associate that host with the credential's name.

> The credential's name is what gets referenced in the YAML frontmatter and must use lowercase letters, numbers, and hyphen-separators.

Credentials are encrypted at rest and never enter your Goal's VM. Instead, your Goal sends the placeholder `telos-proxy-v1` where the key goes, and a proxy outside the VM replaces it with the real key on requests that match your `network` rules. For a credential sent in the `Authorization` header:

```bash
curl https://api.example.com/reports/latest \
  -H 'Authorization: Bearer telos-proxy-v1'
```

If the credential uses a custom header, send the placeholder there, like `X-Vault-Token: telos-proxy-v1`. For a client that reads its key from an environment variable, set that variable to `telos-proxy-v1` yourself. Credentials don't set environment variables. The placeholder is public, not a secret.

**Your Goal can use credentials, but never see them**. It can still make any request your rules allow, so we recommend using a least-privilege key and narrowing access with `methods` and `paths`.

A few additional details on this feature:

- Outbound access is only for HTTPS (no raw TCP/UDP) requests.
- Credentialed entries require an exact hostname, and paths must be exact or end in `/*`.
- Network-only entries can use a wildcard host with a leading `*.`, like `*.example.com`.
- One credential can serve multiple declared hosts.
- Only owners and admins of a workspace can create, edit, or delete credentials.

## Access Model

Telos uses a visitor's identity to determine their level of access to a Goal's service.

### Authentication

There are two ways to establish your identity.

In a browser, sign in with Telos. Visitors who need to sign in are sent to sign in, then returned to the page they asked for.

From a program (e.g. a script or `curl`), send an access token in the `Telos-Token` header:

```bash
curl https://reading-list-c7d2f0a4e8.usetelos.ai/books \
  -H 'Telos-Token: <token>'
```

Workspace owners and admins can create and revoke tokens in the Goal's dashboard in the web UI. A token is shown once, when it is created, and stops working as soon as it is revoked. A program using one always has the `token` role, whoever created it.

### Authorization

#### Platform-level: who can open the service

Telos checks this before a request reaches the service. By default, only members of the Goal's workspace can open it. From the Goal's **Share** menu, owners and admins can also let in:

- **Specific people:** invite them by email. An invite is for that one Goal only, and it can always be revoked.
- **Anyone with the link:** anyone can open the service without signing in. This is off by default.

For each, choose **Service only** or **Service and goal**, which also shows them a read-only Goal page.

#### Service-level: what they can do

The generated service receives each visitor's identity and can restrict actions based on their role:

| Role | Who |
|---|---|
| `anyone` | Everyone else, when **Anyone with the link** is on |
| `invited` | Someone invited to the Goal by email |
| `member` | A member of the Goal's workspace |
| `admin` | An admin of the Goal's workspace |
| `owner` | An owner of the Goal's workspace |
| `token` | A program using an access token, created and revoked in the Goal's dashboard |

Set the rules in your goal spec. For example, for a reading list:

```markdown
- Anyone can browse books.
- Only invited people, workspace members, and access tokens can add books.
- Only admins and owners can delete books.
```

Write them in natural language; no special strings are needed. The agent interprets them and enforces them in the service's code.

"Anyone" does not mean public by default; it means anyone who can open the service.
