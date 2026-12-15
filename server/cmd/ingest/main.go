package main

import (
	"context"
	"encoding/xml"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"regexp"
	"strings"
	"time"

	"cloud.google.com/go/firestore"
	"github.com/telpirion/MyHerodotus/ai"
	db "github.com/telpirion/MyHerodotus/databases"
)

const (
	targetChunkChars = 1600
	overlapChars     = 200
)

type rawChunk struct {
	ID         string
	Source     string
	Work       string
	Citation   string
	Content    string
	EmbedText  string
	ChunkIndex int
}

var bookHeaderRe = regexp.MustCompile(`^BOOK [IVX]+$`)

func main() {
	projectID := flag.String("project", firstNonEmpty(os.Getenv("PROJECT_ID"), os.Getenv("GOOGLE_CLOUD_PROJECT")), "GCP project ID")
	dbName := flag.String("database", db.DBNameFromEnv(), "Firestore database ID")
	collection := flag.String("collection", db.EmbeddingCollectionFromEnv(), "Firestore target collection")
	herodotusPath := flag.String("herodotus", "../data/history.mb.txt", "Path to Herodotus Histories plain text")
	pausaniasPath := flag.String("pausanias", "../data/pausanias.perseus-eng2.xml", "Path to Pausanias Description of Greece TEI XML")
	sourceFilter := flag.String("source", "all", "Which corpus to ingest: all, herodotus, pausanias")
	batchSize := flag.Int("batch-size", 16, "Number of chunks per Vertex AI embedding request")
	limit := flag.Int("limit", 0, "Optional max chunks to ingest (0 = all)")
	dryRun := flag.Bool("dry-run", false, "Parse and chunk inputs without calling Vertex AI or Firestore")
	queryText := flag.String("query", "", "If set, run a vector search query against Firestore and print top matches")
	answerQuery := flag.Bool("answer", false, "When paired with -query, also generate a grounded Gemini RAG reply")
	topK := flag.Int("top-k", 5, "Number of vector search results to print for -query")
	flag.Parse()

	ctx := context.Background()

	if strings.TrimSpace(*queryText) != "" {
		if *projectID == "" {
			log.Fatal("-project (or PROJECT_ID) is required for -query")
		}
		if err := runQuery(ctx, *projectID, *dbName, *collection, *queryText, *topK, *answerQuery); err != nil {
			log.Fatalf("query failed: %v", err)
		}
		return
	}

	var chunks []rawChunk
	switch strings.ToLower(strings.TrimSpace(*sourceFilter)) {
	case "all":
		h, err := parseHerodotus(*herodotusPath)
		if err != nil {
			log.Fatalf("parse Herodotus: %v", err)
		}
		p, err := parsePausanias(*pausaniasPath)
		if err != nil {
			log.Fatalf("parse Pausanias: %v", err)
		}
		chunks = append(h, p...)
		fmt.Printf("Parsed %d Herodotus chunks and %d Pausanias chunks (%d total)\n", len(h), len(p), len(chunks))
	case "herodotus":
		h, err := parseHerodotus(*herodotusPath)
		if err != nil {
			log.Fatalf("parse Herodotus: %v", err)
		}
		chunks = h
		fmt.Printf("Parsed %d Herodotus chunks\n", len(h))
	case "pausanias":
		p, err := parsePausanias(*pausaniasPath)
		if err != nil {
			log.Fatalf("parse Pausanias: %v", err)
		}
		chunks = p
		fmt.Printf("Parsed %d Pausanias chunks\n", len(p))
	default:
		log.Fatalf("invalid -source %q (expected all, herodotus, or pausanias)", *sourceFilter)
	}

	if *limit > 0 && *limit < len(chunks) {
		chunks = chunks[:*limit]
		fmt.Printf("Truncated to first %d chunks via -limit\n", len(chunks))
	}

	if *dryRun {
		printSamples(chunks)
		return
	}

	if *projectID == "" {
		log.Fatal("-project (or PROJECT_ID) is required")
	}
	if *batchSize <= 0 || *batchSize > 100 {
		log.Fatalf("invalid -batch-size %d (expected 1..100)", *batchSize)
	}

	aiCfg := ai.ConfigFromEnv(*projectID)
	aiSvc, err := ai.NewService(ctx, aiCfg, nil)
	if err != nil {
		log.Fatalf("init AI service: %v", err)
	}
	store, err := db.NewStore(ctx, *projectID, *dbName)
	if err != nil {
		log.Fatalf("init Firestore store: %v", err)
	}
	defer store.Close()

	start := time.Now()
	total := len(chunks)
	for i := 0; i < total; i += *batchSize {
		end := min(i+*batchSize, total)
		batch := chunks[i:end]
		texts := make([]string, len(batch))
		for j, c := range batch {
			texts[j] = c.EmbedText
		}

		vecs, err := embedWithRetry(ctx, aiSvc, texts)
		if err != nil {
			log.Fatalf("embed batch [%d:%d]: %v", i, end, err)
		}

		docs := make(map[string]db.GuideDocument, len(batch))
		for j, c := range batch {
			docs[c.ID] = db.GuideDocument{
				Content:    c.Content,
				Source:     c.Source,
				Work:       c.Work,
				Citation:   c.Citation,
				ChunkIndex: c.ChunkIndex,
				Embedding:  firestore.Vector32(vecs[j]),
			}
		}

		if err := store.UpsertGuides(ctx, *collection, docs); err != nil {
			log.Fatalf("upsert batch [%d:%d]: %v", i, end, err)
		}

		if end == total || (i / *batchSize)%10 == 0 {
			fmt.Printf("Ingested %d/%d chunks (%.1fs elapsed)\n", end, total, time.Since(start).Seconds())
		}
	}
	fmt.Printf("Done! Upserted %d documents into %s/%s in %.1fs\n", total, *dbName, *collection, time.Since(start).Seconds())
}

func embedWithRetry(ctx context.Context, svc *ai.Service, texts []string) ([][]float32, error) {
	var lastErr error
	for attempt := range 5 {
		reqCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
		vecs, err := svc.EmbedDocuments(reqCtx, texts)
		cancel()
		if err == nil {
			return vecs, nil
		}
		lastErr = err
		backoff := time.Duration(attempt+1) * 2 * time.Second
		log.Printf("embed attempt %d failed (%v); retrying in %s", attempt+1, err, backoff)
		time.Sleep(backoff)
	}
	return nil, lastErr
}

type cliRetriever struct {
	store      *db.Store
	collection string
}

func (r cliRetriever) SearchPassages(ctx context.Context, query []float32, limit int) ([]db.RetrievedPassage, error) {
	return r.store.SearchPassages(ctx, r.collection, query, limit)
}

func runQuery(ctx context.Context, projectID, dbName, collection, query string, topK int, withAnswer bool) error {
	store, err := db.NewStore(ctx, projectID, dbName)
	if err != nil {
		return err
	}
	defer store.Close()

	aiSvc, err := ai.NewService(ctx, ai.ConfigFromEnv(projectID), cliRetriever{store: store, collection: collection})
	if err != nil {
		return err
	}

	vec, err := aiSvc.EmbedQuery(ctx, query)
	if err != nil {
		return err
	}
	fmt.Printf("Query: %q (embedding dim=%d)\n\n", query, len(vec))

	passages, err := store.SearchPassages(ctx, collection, vec, topK)
	if err != nil {
		return err
	}
	if len(passages) == 0 {
		fmt.Println("No matching passages found.")
		return nil
	}
	for i, p := range passages {
		preview := p.Content
		if len(preview) > 260 {
			preview = preview[:260] + "..."
		}
		fmt.Printf("%d. [%s | %s | dist=%.4f] (%s)\n   %s\n\n", i+1, p.Source, p.Citation, p.Distance, p.ID, strings.ReplaceAll(preview, "\n", " "))
	}
	if withAnswer {
		reply, _, err := aiSvc.Predict(ctx, query, string(ai.ModalityEmbeddingsAssisted), nil)
		if err != nil {
			return fmt.Errorf("predict: %w", err)
		}
		fmt.Printf("=== Grounded Gemini Reply ===\n%s\n", reply)
	}
	return nil
}

func printSamples(chunks []rawChunk) {
	seen := map[string]int{}
	for _, c := range chunks {
		if seen[c.Source] >= 2 {
			continue
		}
		seen[c.Source]++
		preview := c.Content
		if len(preview) > 180 {
			preview = preview[:180] + "..."
		}
		fmt.Printf("Sample %s | %s | len=%d | %s\n", c.ID, c.Citation, len(c.Content), preview)
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

func collapseWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func parseHerodotus(path string) ([]rawChunk, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")

	type bookData struct {
		title      string
		muse       string
		paragraphs []string
	}
	var books []bookData
	var cur *bookData
	var paraBuf strings.Builder
	expectMuse := false

	flushPara := func() {
		if cur == nil {
			paraBuf.Reset()
			return
		}
		if text := collapseWhitespace(paraBuf.String()); text != "" {
			cur.paragraphs = append(cur.paragraphs, text)
		}
		paraBuf.Reset()
	}

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "THE END") {
			break
		}
		if cur != nil && strings.HasPrefix(trimmed, "----------------------------------------------------------------------") {
			flushPara()
			continue
		}
		if bookHeaderRe.MatchString(trimmed) {
			flushPara()
			books = append(books, bookData{title: trimmed})
			cur = &books[len(books)-1]
			expectMuse = true
			continue
		}
		if cur == nil {
			continue
		}
		if trimmed == "" {
			flushPara()
			continue
		}
		if expectMuse {
			if len(trimmed) <= 24 && !strings.Contains(trimmed, ".") {
				cur.muse = trimmed
				expectMuse = false
				continue
			}
			expectMuse = false
		}
		if paraBuf.Len() > 0 {
			paraBuf.WriteByte(' ')
		}
		paraBuf.WriteString(trimmed)
	}
	flushPara()

	var chunks []rawChunk
	idx := 0
	for _, bk := range books {
		label := titleCaseBook(bk.title)
		if bk.muse != "" {
			label = fmt.Sprintf("%s (%s)", label, bk.muse)
		}
		texts := groupParagraphs(bk.paragraphs, targetChunkChars, overlapChars)
		for partIdx, text := range texts {
			idx++
			citation := fmt.Sprintf("%s, passage %d", label, partIdx+1)
			chunks = append(chunks, rawChunk{
				ID:         fmt.Sprintf("herodotus-%04d", idx),
				Source:     "Herodotus",
				Work:       "The Histories",
				Citation:   citation,
				Content:    text,
				EmbedText:  fmt.Sprintf("Herodotus, The Histories, %s\n%s", label, text),
				ChunkIndex: idx,
			})
		}
	}
	return chunks, nil
}

func titleCaseBook(s string) string {
	parts := strings.Fields(s)
	if len(parts) == 2 && parts[0] == "BOOK" {
		return "Book " + parts[1]
	}
	return s
}

func parsePausanias(path string) ([]rawChunk, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	// Go's encoding/xml does not load external DTDs or expand external entities.
	dec := xml.NewDecoder(f)
	dec.Strict = true

	type section struct {
		num  string
		text string
	}

	var divStack []string
	var bookNum, bookName, chapterNum, sectionNum string
	var headBuf, secBuf strings.Builder
	var chapterSections []section
	inBody := false
	inBookHead := false
	noteDepth := 0

	var chunks []rawChunk
	idx := 0

	flushChapter := func() {
		if len(chapterSections) == 0 {
			return
		}
		bookLabel := "Book " + bookNum
		if bookName != "" {
			bookLabel = fmt.Sprintf("Book %s (%s)", bookNum, bookName)
		}

		var curBuf strings.Builder
		startSec, endSec := "", ""
		emit := func() {
			text := collapseWhitespace(curBuf.String())
			curBuf.Reset()
			if text == "" {
				return
			}
			for _, piece := range splitLongText(text, targetChunkChars, overlapChars) {
				idx++
				ref := fmt.Sprintf("%s.%s.%s", bookNum, chapterNum, startSec)
				if endSec != "" && endSec != startSec {
					ref = fmt.Sprintf("%s.%s.%s-%s", bookNum, chapterNum, startSec, endSec)
				}
				citation := fmt.Sprintf("%s, %s", bookLabel, ref)
				chunks = append(chunks, rawChunk{
					ID:         fmt.Sprintf("pausanias-%04d", idx),
					Source:     "Pausanias",
					Work:       "Description of Greece",
					Citation:   citation,
					Content:    piece,
					EmbedText:  fmt.Sprintf("Pausanias, Description of Greece, %s\n%s", citation, piece),
					ChunkIndex: idx,
				})
			}
		}

		for _, s := range chapterSections {
			if curBuf.Len() > 0 && curBuf.Len()+1+len(s.text) > targetChunkChars {
				emit()
				startSec = ""
				endSec = ""
			}
			if startSec == "" {
				startSec = s.num
			}
			endSec = s.num
			if curBuf.Len() > 0 {
				curBuf.WriteByte(' ')
			}
			curBuf.WriteString(s.text)
		}
		emit()
		chapterSections = chapterSections[:0]
	}

	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}

		switch t := tok.(type) {
		case xml.StartElement:
			name := t.Name.Local
			if name == "body" {
				inBody = true
				continue
			}
			if !inBody {
				continue
			}
			if name == "note" {
				noteDepth++
				continue
			}
			if name == "div" {
				subtype := xmlAttr(t.Attr, "subtype")
				n := xmlAttr(t.Attr, "n")
				divStack = append(divStack, subtype)
				switch subtype {
				case "book":
					flushChapter()
					bookNum = n
					bookName = ""
					chapterNum = ""
					sectionNum = ""
				case "chapter":
					flushChapter()
					chapterNum = n
					sectionNum = ""
				case "section":
					sectionNum = n
					secBuf.Reset()
				}
			} else if name == "head" && bookNum != "" && chapterNum == "" && noteDepth == 0 {
				inBookHead = true
				headBuf.Reset()
			} else if name == "l" && sectionNum != "" && noteDepth == 0 && secBuf.Len() > 0 {
				secBuf.WriteByte(' ')
			}

		case xml.CharData:
			if !inBody || noteDepth > 0 {
				continue
			}
			if inBookHead {
				headBuf.Write(t)
			} else if sectionNum != "" {
				secBuf.Write(t)
			}

		case xml.EndElement:
			name := t.Name.Local
			if name == "body" {
				flushChapter()
				inBody = false
				continue
			}
			if !inBody {
				continue
			}
			if name == "note" && noteDepth > 0 {
				noteDepth--
				continue
			}
			if name == "head" && inBookHead {
				bookName = collapseWhitespace(headBuf.String())
				inBookHead = false
				continue
			}
			if name == "div" && len(divStack) > 0 {
				subtype := divStack[len(divStack)-1]
				divStack = divStack[:len(divStack)-1]
				switch subtype {
				case "section":
					if text := collapseWhitespace(secBuf.String()); text != "" {
						chapterSections = append(chapterSections, section{num: sectionNum, text: text})
					}
					secBuf.Reset()
					sectionNum = ""
				case "chapter":
					flushChapter()
					chapterNum = ""
				case "book":
					flushChapter()
					bookNum = ""
					bookName = ""
				}
			}
		}
	}
	return chunks, nil
}

func xmlAttr(attrs []xml.Attr, name string) string {
	for _, a := range attrs {
		if a.Name.Local == name {
			return strings.TrimSpace(a.Value)
		}
	}
	return ""
}

func groupParagraphs(paragraphs []string, maxChars, overlap int) []string {
	var out []string
	var cur strings.Builder
	for _, p := range paragraphs {
		if len(p) > maxChars {
			if cur.Len() > 0 {
				out = append(out, cur.String())
				cur.Reset()
			}
			out = append(out, splitLongText(p, maxChars, overlap)...)
			continue
		}
		if cur.Len() > 0 && cur.Len()+2+len(p) > maxChars {
			prev := cur.String()
			out = append(out, prev)
			cur.Reset()
			if tail := tailWords(prev, overlap); tail != "" && len(tail)+2+len(p) <= maxChars {
				cur.WriteString(tail)
				cur.WriteString("\n\n")
			}
		}
		if cur.Len() > 0 && !strings.HasSuffix(cur.String(), "\n\n") {
			cur.WriteString("\n\n")
		}
		cur.WriteString(p)
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

func splitLongText(text string, maxChars, overlap int) []string {
	if len(text) <= maxChars {
		return []string{text}
	}
	words := strings.Fields(text)
	var out []string
	var cur []string
	curLen := 0
	for _, w := range words {
		add := len(w)
		if curLen > 0 {
			add++
		}
		if curLen > 0 && curLen+add > maxChars {
			chunk := strings.Join(cur, " ")
			out = append(out, chunk)
			tail := strings.Fields(tailWords(chunk, overlap))
			cur = tail
			curLen = len(strings.Join(cur, " "))
		}
		cur = append(cur, w)
		if curLen > 0 {
			curLen++
		}
		curLen += len(w)
	}
	if len(cur) > 0 {
		out = append(out, strings.Join(cur, " "))
	}
	return out
}

func tailWords(s string, maxChars int) string {
	if maxChars <= 0 || len(s) <= maxChars {
		return s
	}
	cut := s[len(s)-maxChars:]
	if idx := strings.IndexByte(cut, ' '); idx >= 0 && idx+1 < len(cut) {
		return strings.TrimSpace(cut[idx+1:])
	}
	return strings.TrimSpace(cut)
}
