# Embeddings

`embeddings.py` and `Dockerfile` in this directory are an archived PyTorch n-gram tutorial experiment (they save a `.pt` model to Cloud Storage and do not write to Firestore).

For active Firestore vector-search ingestion (Herodotus's *Histories* and Pausanias's *Description of Greece* using `gemini-embedding-001` at 768 dimensions with `COSINE` distance), use the Go CLI at `server/cmd/ingest`:

```sh
cd server
go run ./cmd/ingest -dry-run
go run ./cmd/ingest -project telpirion-com -database myherodotus -collection Guides
go run ./cmd/ingest -project telpirion-com -query "What did Pausanias see at Delphi?"
```
