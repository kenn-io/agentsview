# AgentsView docs maintainer guide

Edit this directory to update <https://agentsview.io>. The homepage and guide
are HTML pages under `website/`. Zensical turns the public Markdown guides into
pages under `/docs/`.

Text lives on `main`. Images live on separate asset branches so normal clones do
not download screenshots and other large media.

## Writing and maintenance style

- Write for the person trying to use or maintain AgentsView. Lead with the
  outcome, name who does what, use short sentences, and explain unfamiliar
  terms.
- Organize around reader questions. Put purpose and current capabilities first;
  separate limitations and future work. Use only the sections the topic needs.
- Give each bullet one main idea. Use numbered steps for sequences, paragraphs
  for rationale, and tables or diagrams when they clarify a comparison or
  flow.
- State rules directly. Preserve exact commands, field names, authorization
  checks, limits, and failure behavior when simplifying the wording.
- Give each fact an owning guide or reference and link to it elsewhere. Update
  that section instead of appending a narrative of the latest change. Indexes
  should route readers, not repeat implementation status.
- Describe current architecture separately from approved but unbuilt work,
  proposals, and historical decisions. Preserve rationale, approvals, and
  active exceptions with their removal conditions. Label superseded designs
  and keep them outside normal navigation. Keep plans and historical decisions
  in the unpublished maintainer directories below.
- Keep the website, its Markdown companions, `README.md`, and documentation on
  message. Check claims against source, distinguish the latest release from
  newer `main` functionality using release tags, and update each website
  page's Markdown companion when changing its copy.
- Write changelog entries in plain language for people who do not live in the
  codebase. Lead each entry with the outcome a user or operator will notice;
  put implementation details after that outcome only when they help the reader
  act or understand a limit.
- Verify release notes against the release tags and source. Credit contributors
  from merged pull requests or commit history; do not infer contributions from
  names or issue participation alone.
- Regenerate the full screenshot set for every release and store it on the
  `docs-generated-assets` orphan branch. Add captures for new visible
  features, inspect the images, and preview the assembled website locally
  before opening the release documentation pull request. Follow
  [the capture guide](screenshots/README.md).

## Site structure

- `/` and `/guide/`: static marketing pages from `website/`.
- `/docs/**`: Zensical-rendered documentation from the top-level `*.md` pages.
- Every published page has a raw Markdown twin: `/index.md`, `/guide.md`,
  `/docs/index.md`, and `/docs/<page>.md` beside each `/docs/<page>/` route.
- `/llms.txt`: hand-maintained machine-readable index of the Markdown twins. Add
  every new public page to `zensical.toml`, `llms.txt`, and
  `scripts/check_built_site.py` (`DOCS_PAGES`), plus the redirect tables if it
  replaces an old URL.
- Legacy root docs URLs (`/quickstart/`, `/usage.md`, `/assets/...`) redirect
  permanently to their `/docs/` equivalents via `vercel.json`.

## Layout

- `*.md`: public docs source, rendered under `/docs/`.
- `website/`: marketing tier (HTML, CSS, fonts, Markdown twins) copied to the
  site root at build time.
- `llms.txt`: machine-readable page index published at the site root.
- `agents/`, `internal/`, and `superpowers/`: maintainer references excluded
  from the published site.
- `zensical.toml`: Zensical site configuration and navigation.
- `pyproject.toml` and `uv.lock`: pinned docs toolchain.
- `vercel.json` and `vercel-build.sh`: Vercel project configuration, including
  the legacy-URL redirect table.
- `zensical-docs.sh`: builds from a temporary public-docs copy so maintainer
  files are excluded, then assembles the website tier, Markdown twins,
  `llms.txt`, and root sitemap into `site/`. It then runs
  `scripts/first_paint.py`, which embeds the fonts in the site's stylesheets
  and inlines `scripts/hold-first-paint.js` in every page, so no page paints
  text in a fallback face.
- `assets/hydrate-assets.sh`: hydrates ignored local assets from orphan
  branches.
- `assets/update-static-assets-branch.sh`: updates curated static assets.
- `screenshots/`: Docker/Playwright screenshot generator and generated asset
  branch updater.
- `scripts/check_built_site.py` and `scripts/check_vercel_redirects.py`:
  post-build validation. CI also runs the shared
  [first-paint check](https://github.com/kenn-io/actions/tree/main/first-paint)
  on `site/`.

`docs/assets/static/`, `docs/assets/generated/`, `docs/site/`, `docs/.venv/`,
and `docs/zensical-public-docs.*` are ignored local outputs.

## Asset Branches

- `docs-assets`: curated static media, including the architecture diagram and
  Open Graph image.
- `docs-generated-assets`: generated UI screenshots.

Docs pages should reference media through:

- `/assets/static/...` for curated assets.
- `/assets/generated/...` for generated screenshots.

Do not commit image media to `main`.

## Local Development

Install the docs toolchain:

```bash
make docs-install
```

Hydrate assets and build:

```bash
AGENTSVIEW_DOCS_USE_LOCAL_ASSET_BRANCHES=1 make docs-build
```

Preview the docs tier with live reload (absolute `/docs/` and marketing links do
not resolve in this mode):

```bash
AGENTSVIEW_DOCS_USE_LOCAL_ASSET_BRANCHES=1 make docs-serve
```

Preview the full assembled site (marketing tier, `/docs/`, Markdown twins) after
a build:

```bash
AGENTSVIEW_DOCS_USE_LOCAL_ASSET_BRANCHES=1 make docs-build
make docs-preview
```

Run docs validation:

```bash
AGENTSVIEW_DOCS_USE_LOCAL_ASSET_BRANCHES=1 make docs-check
```

Without `AGENTSVIEW_DOCS_USE_LOCAL_ASSET_BRANCHES=1`, hydration force-fetches
`origin/docs-assets` and `origin/docs-generated-assets` to avoid stale local
asset refs.

## Updating Generated Screenshots

Generate the complete set on the managed capture worker and review its images
and assembled preview. Follow the [capture guide](screenshots/README.md) for
pinned inputs, repeatability checks, and retained results.

Import the reviewed job's asset directory into the local orphan branch:

```bash
bash docs/screenshots/update-generated-assets-branch.sh --source "$CAPTURE_ASSETS"
```

Add `--push` only when publication is authorized. The corpus and build inputs
remain in private managed storage.

## Updating Static Assets

Hydrate or stage curated media under ignored `docs/assets/static/`, then update
the local `docs-assets` orphan branch:

```bash
make docs-assets-branch
```

Push it only when curated static assets should be published:

```bash
bash docs/assets/update-static-assets-branch.sh --push
```

## Publishing

The `agentsview.io` Vercel project uses this `docs/` folder as its root:
deployments upload `docs/` and Vercel builds the site there. `vercel.json`
supplies the build settings:

| Setting          | Value                                    |
| ---------------- | ---------------------------------------- |
| Install command  | `uv sync --frozen --no-dev`              |
| Build command    | `uv run --frozen bash ./vercel-build.sh` |
| Output directory | `site`                                   |

Link `docs/` to that project once. Add `--scope <team>` when your Vercel account
belongs to more than one team:

```bash
(cd docs && vercel link --project agentsview.io)
```

`make docs-deploy` and `make docs-deploy-staging` run `scripts/docs-deploy.sh`,
which deploys from `docs/` and stops unless `docs/.vercel/project.json` names
`agentsview.io`. Without that link the Vercel CLI offers to create a new project
instead. `.vercelignore` keeps `.venv`, local build output, and Vercel
credentials out of the upload; the hydrated `assets/` folders are uploaded
because the Vercel build has no Git checkout.

Deploy committed docs changes with:

```bash
scripts/update-docs.sh --source /managed/attempts/request-1-attempt-1/run-1/capture/assets
```

Create a Vercel preview/staging deployment before production with:

```bash
make docs-deploy-staging
```

Use `make docs-deploy` directly only when the asset branches and local build
state are already correct.
