# Registering OAuth Apps for Sting

> **Status**: Draft (as of 2026-05-30, updated with trust & governance guidance). This guide is being updated in parallel with the OAuth implementation (SKA-466).

Sting supports two authentication methods:

- **OAuth App flows** (recommended / primary path)
- **Personal Access Tokens (PATs)** (legacy fallback)

This guide explains how to register an OAuth App so Sting can use modern OAuth-based login (similar to `gh auth login` and `glab auth login --device`).

Sting ships with credentials for **official Skaphos-published OAuth Apps** on both github.com and gitlab.com. For self-hosted GitLab (or GitHub Enterprise Server) you register your own application. You can always register and use your own app on any provider.

## Why Register an OAuth App?

- Better user experience (browser or device code flow, no manual token copying for most users).
- Proper support for GitHub Enterprise Server (GHES) and self-hosted GitLab.
- Token refresh capabilities (future).
- Clear separation of credentials from ambient `GITHUB_TOKEN` / `GITLAB_TOKEN`.

OAuth is the happy path. PATs remain fully supported for automation, CI, air-gapped environments, and cases where registering an app is impractical.

## Public App vs. Your Own App: Trust and Governance

Sting ships with official Skaphos OAuth Apps for github.com and gitlab.com. This provides a convenient out-of-the-box experience, similar to `gh auth login` and `glab auth login`.

**However, using the public Skaphos app has trust and governance implications:**

- All users authorize the *same* third-party application (the Skaphos/Sting OAuth App).
- While each person receives their own user-specific token (they can only access what *they* can access), the app registration itself becomes a shared artifact in every authorizing user's (and their organization's) audit logs.
- Organizations with strict security policies, compliance requirements, or OAuth App allow-lists may not want a third-party vendor app appearing in their environment.
- Any future change to the scopes requested by Sting affects everyone using the public app.

**Recommendation:**

- **Individuals and small teams** can comfortably use the public Skaphos apps on github.com and gitlab.com.
- **Organizations, companies, and teams with security/compliance needs** should plan to register and use their own OAuth Applications long-term. This gives you:
  - Full control over the app name, scopes, and branding in your environment.
  - Clear ownership and audit trail inside your GitHub/GitLab organization.
  - The ability to apply your own policies, restrictions, and revocation processes.
  - Reduced reliance on an external vendor's OAuth App registration.

We intentionally made "bring your own app" a first-class, well-supported path (especially easy on self-hosted and GitHub Enterprise instances). See the provider sections below for registration details and how to pass your own credentials via `--client-id` / environment variables.

## GitHub (github.com and GitHub Enterprise Server)

### Recommended Settings

When registering the app, use these values:

| Field                        | Recommended Value                                      | Notes |
|-----------------------------|-------------------------------------------------------|-------|
| **Application name**        | `Sting CLI` (or `MyOrg Sting CLI`)                    | Clear and descriptive |
| **Homepage URL**            | `https://github.com/skaphos/sting` or your internal docs | Can be any valid URL |
| **Authorization callback URL** | `http://127.0.0.1/callback` (and optionally `http://localhost/`) | Required for web flow fallback. Match exactly what Sting will use. |
| **Device flow**             | **Enabled**                                           | Critical for good CLI experience |
| **Client secret**           | Generate one                                          | Will be embedded (public client reality for CLIs) |

### Steps on GitHub.com (public)

1. Go to **Settings → Developer settings → OAuth Apps** (or [https://github.com/settings/apps](https://github.com/settings/apps)).
2. Click **New OAuth App**.
3. Fill in the form using the table above.
4. Click **Register application**.
5. Copy the **Client ID**. Optionally generate a **Client Secret**.
6. (Optional but recommended) Note the app in your security/compliance records.

### Steps on GitHub Enterprise Server (GHES)

**Important**: OAuth Apps on GHES are registered **per GHES instance**, not on github.com.

1. Log into your GHES instance.
2. Go to your profile → **Settings → Developer settings → OAuth Apps**.
3. Click **New OAuth App**.
4. Use the same recommended settings above (the callback URLs are the same).
5. **Enable Device Flow**.
6. Save the **Client ID** and **Client Secret** for that specific GHES hostname.

You will need to provide these credentials to Sting when using `sting auth github --hostname your-ghes.example.com` (exact mechanism will be documented once the configuration surface is finalized).

### Using Your Own App with Sting

Sting will support configuring custom client credentials (via config file or environment variables) so teams can use their own registered apps. This is especially useful for:

- GHES instances
- Organizations with strict audit or branding requirements
- Fine-grained scope control

Until the configuration support lands, GitHub PAT fallback remains available through `STING_TOKEN`, `token:` in `config.yaml`, or `--token` on commands that accept it.

## GitLab (gitlab.com and self-hosted)

Sting uses GitLab's native **Device Authorization Grant** flow (the same approach as `glab auth login --device`). This is the recommended path for CLIs.

Sting ships with credentials for an official Skaphos OAuth App on gitlab.com. The public app is registered as **non-confidential**, so only the Client ID is needed (`sting auth gitlab` works out of the box with no extra flags). For any self-hosted GitLab instance you must register your own application.

### Recommended Settings

| Field                              | Recommended Value                                      | Notes |
|------------------------------------|--------------------------------------------------------|-------|
| **Name**                           | `Sting CLI` (or `MyOrg Sting CLI`)                     | Clear and descriptive |
| **Redirect URI**                   | `http://127.0.0.1/callback` or `urn:ietf:wg:oauth:2.0:oob` | Required by the form; not used for pure device flow |
| **Scopes**                         | `read_api` (minimum and recommended)                   | Sting only reads commit history. `api` also works. |
| **Confidential**                   | **No** (recommended for the public gitlab.com app)     | Non-confidential apps do not have a client secret. Confidential apps require a secret. |
| **Device authorization grant flow**| **Enabled / Checked**                                  | **Critical** — this enables the flow Sting uses |

### Steps on GitLab.com

1. Go to **User Settings → Applications** (or for a group: the group → **Settings → Applications**).
2. Click **Add new application**.
3. Fill in the form using the table above.
4. **Important**: Check the box labeled **Device authorization grant flow**.
5. Select the `read_api` scope (or `api` if you prefer broader access).
6. Leave **Confidential** unchecked if you want the simplest experience (no client secret will be generated).
7. Click **Save application**.
8. Copy the **Application ID** — this is your Client ID.
9. (Only for confidential apps) Copy the **Secret** if you need it for `--client-secret`.

Then authenticate with:

```bash
sting auth gitlab --client-id <YOUR_APPLICATION_ID>
# or for a self-hosted instance:
sting auth gitlab --hostname gitlab.example.com --client-id <YOUR_ID>
```

### Steps on Self-Hosted GitLab

The process is identical, but you perform it on your own instance.

1. Log into your GitLab instance.
2. Go to your profile → **User Settings → Applications**, or the equivalent group/admin path.
3. Use the URL pattern: `https://gitlab.example.com/-/user_settings/applications`
4. Click **Add new application**.
5. Fill in the form (same table as above).
6. **Check "Device authorization grant flow"**.
7. Select `read_api` scope.
8. For the simplest setup, leave the app non-confidential (no secret generated).
9. Save and copy the **Application ID** (Client ID).

If the instance does not support device flow (older GitLab or the checkbox is missing), fall back to:

```bash
# Read the token from a file so it never lands in shell history:
sting auth gitlab --hostname gitlab.example.com --with-token < token-file
```

Client secrets are only relevant when you deliberately create a confidential application. For normal use (including the public gitlab.com app) you only need the Client ID.

### Using Your Own App (Bring Your Own)

This is the normal path for GitLab today:

- Use `--client-id` (and optionally `--client-secret`) on the command line.
- Or set the environment variables `STING_GITLAB_CLIENT_ID` and `STING_GITLAB_CLIENT_SECRET`.
- These can be different per host when using `--hostname`.

This model is intentional and matches how most teams use `glab` with self-hosted GitLab. Organizations with strict requirements can register their own apps with custom names, scopes, and audit trails.

## Scopes Sting Needs

Sting only **reads** data, but the scopes GitHub offers to classic OAuth apps are
not all read-only.

**GitHub OAuth login** (`sting auth github`) requests a single scope:
- `repo`

`repo` is the narrowest classic OAuth scope that reaches private repositories,
and GitHub offers no read-only variant. It grants **read and write** access to
private repositories (code, pull requests, issues, and more). Sting never calls
a write endpoint, but the stored token is technically capable of writes. Sting
does not request `gist` or `read:org`: it calls no gist, organization-membership,
or team APIs.

**Least privilege on GitHub:** if that trade-off is not acceptable, do not use
the OAuth login. Create a **fine-grained personal access token** limited to the
repositories you want queried, with these read-only repository permissions, and
supply it through the dedicated-token path (`STING_TOKEN`, `--token`, or the
`token` config key):

| Permission | Access | Needed for |
| --- | --- | --- |
| Metadata | Read | repository lookup and org repository listing (always granted) |
| Contents | Read | commits, commit details and diffs, branch comparison, commit search |
| Pull requests | Read | PR activity, the PR inbox, and open-PR commit augmentation |

Public-repository queries need no permissions at all. For organizations that
enforce SAML SSO, the token must also be authorized for the organization.

**GitLab**:
- `read_api` (recommended — read-only access to the API, sufficient for commit history)
- `api` (broader, also works)

Sting requests `read_api` for GitLab, which is read-only. Sting will surface clear errors if required access is missing.

## Security Considerations

- CLI tools are **public clients**. The Client Secret must be embedded in the binary for confidential apps. This is an accepted pattern (see GitHub's official guidance on public clients and the `gh` CLI implementation). The public Skaphos apps on github.com and gitlab.com are registered as non-confidential where possible, so no secret is required for normal use.
- Prefer **Device Flow** when possible.
- Using a vendor-published OAuth App (even the official ones from GitHub or GitLab CLIs) creates a shared trust root. While tokens remain per-user, the app appears in organizational audit logs and authorized app lists. Organizations with strong governance, compliance, or third-party app policies should register their own OAuth Applications instead of relying on the public Skaphos apps long-term. This is the recommended path for most companies and teams.

## Migration and Fallbacks

- Existing users with `token` / `STING_TOKEN` or `gitlab_token` continue to work unchanged.
- `sting auth status` will clearly indicate whether you are using OAuth tokens or legacy PATs.
- PATs are the documented fallback for situations where OAuth registration is not feasible.

## Next Steps / Status

- GitHub OAuth (with public Skaphos app + GHES bring-your-own) is fully implemented and documented.
- GitLab OAuth device flow is implemented with a public Skaphos app for gitlab.com + self-hosted bring-your-own support.
- This registration guide now includes explicit guidance on the trust and governance tradeoffs of the public apps vs. registering your own (see the new "Public App vs. Your Own App: Trust and Governance" section).
- This registration guide is being kept in sync with the code (see `sting auth gitlab --help` and the error messages for the latest instructions).

See also:
- [ADR 0008: OAuth App authentication and multi-provider credential storage](adr/0008-oauth-app-authentication.md)
- Main README (authentication section will be updated when the feature is more widely announced)

Feedback and improvements are welcome.

---

*Drafted on `feature/ska-466` following the Go engineering guidelines and decisions recorded in the ADR and Linear tickets.*
