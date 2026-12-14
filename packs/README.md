# Studio Hub Pluggable Workflow Packs (`packs/`)

Each folder under `packs/<slug>/pack.json` defines a **loosely-coupled, hot-swappable creative workflow pack**:

- `meme-short`: 9s 3-shot fast meme/twist starter pack (`meme`)
- `explainer-short`: 14s 4-shot research/data explainer starter pack (`youtube`)
- `ad-short`: 12s 4-slot ad hook/sell/proof/CTA starter pack (`ecom`)
- `drama-short`: 12s 4-shot drama scene/take-selection starter pack (`drama`)

## Replacing or Adding a Pack (Zero Core Code Changes)

1. Point `STUDIO_PACKS_DIR` to any directory containing `<your-pack>/pack.json` (defaults to `./packs`; falls back to embedded packs if absent).
2. Customize `doc_tabs`, `default_docs`, and `default_shots` (including each shot's default `capability` and `provider`).
3. Restart `api` — the new/updated pack is immediately available in `GET /api/v1/packs`, the React Project Workbench, and `studio-bridge` MCP (`studio_list_packs`).
