package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/DusanKasan/parsemail"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Config holds environment variables
type Config struct {
	DBUrl         string
	SupabaseUrl   string
	SupabaseKey   string // Service Role Key (for Storage upload)
	IngestSecret  string // Shared secret with Stalwart
	StorageBucket string
}

var config Config
var db *pgxpool.Pool

// allowedAttachmentTypes defines the whitelist of permitted MIME types for attachments
var allowedAttachmentTypes = map[string]bool{
	"application/pdf":   true,
	"image/jpeg":        true,
	"image/png":         true,
	"text/plain":        true,
	"application/msword": true,
}

// isAllowedAttachmentType checks if a content type is in the whitelist
func isAllowedAttachmentType(contentType string) bool {
	// Normalize content type (strip charset and other parameters)
	ct := strings.Split(contentType, ";")[0]
	ct = strings.TrimSpace(strings.ToLower(ct))
	return allowedAttachmentTypes[ct]
}

func main() {
	// 1. Load Config
	config = Config{
		DBUrl:         os.Getenv("DATABASE_URL"), // postgres://ingest_bot:password@host:5432/postgres
		SupabaseUrl:   os.Getenv("SUPABASE_URL"),
		SupabaseKey:   os.Getenv("SUPABASE_SERVICE_ROLE_KEY"),
		IngestSecret:  os.Getenv("INGEST_SECRET"),
		StorageBucket: "email-assets",
	}

	if config.DBUrl == "" || config.IngestSecret == "" {
		log.Fatal("Missing environment variables: DATABASE_URL or INGEST_SECRET")
	}

	// 2. Connect to DB
	var err error
	db, err = pgxpool.New(context.Background(), config.DBUrl)
	if err != nil {
		log.Fatalf("Unable to connect to database: %v", err)
	}
	defer db.Close()

	// 3. Start Server
	http.HandleFunc("/ingest", handleIngest)
	http.HandleFunc("/health", handleHealth)
	log.Println("Ingest Bot running on :8080")
	if err := http.ListenAndServe(":8080", nil); err != nil {
		log.Fatal(err)
	}
}

func handleHealth(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(200)
	w.Write([]byte("OK"))
}

func handleIngest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", 405)
		return
	}

	// 1. Security Check
	authHeader := r.Header.Get("X-Ingest-Token")
	if authHeader != config.IngestSecret {
		http.Error(w, "Unauthorized", 401)
		return
	}

	// 2. Parse Email
	// Stalwart sends the raw EML in the body
	email, err := parsemail.Parse(r.Body)
	if err != nil {
		log.Printf("Failed to parse email: %v", err)
		http.Error(w, "Bad Request", 400)
		return
	}

	ctx := context.Background()
	tx, err := db.Begin(ctx)
	if err != nil {
		http.Error(w, "DB Error", 500)
		return
	}
	defer tx.Rollback(ctx)

	// 3. Identify Office (Tenant)
	// We scan the "To" addresses to find a domain that matches an office
	var officeID string
	var recipientEmail string

	for _, addr := range email.To {
		// Extract domain
		parts := strings.Split(addr.Address, "@")
		if len(parts) != 2 {
			continue
		}
		domain := parts[1]

		// DB Lookup
		err := tx.QueryRow(ctx, "SELECT id FROM offices WHERE domain = $1 LIMIT 1", domain).Scan(&officeID)
		if err == nil {
			recipientEmail = addr.Address
			break
		}
	}

	if officeID == "" {
		log.Println("Ignored email: No matching office domain found in TO headers.")
		w.WriteHeader(200) // Acknowledge receipt so Stalwart doesn't retry
		return
	}

	// 4. Identify/Create Constituent (Sender)
	senderEmail := email.From[0].Address
	senderName := email.From[0].Name
	if senderName == "" {
		senderName = senderEmail
	}

	var constituentID string

	// Try to find existing contact
	err = tx.QueryRow(ctx, `
		SELECT constituent_id FROM constituent_contacts
		WHERE office_id = $1 AND value = $2 AND type = 'email'
		LIMIT 1`, officeID, senderEmail).Scan(&constituentID)

	if err != nil {
		// Not found, create Constituent
		err = tx.QueryRow(ctx, `
			INSERT INTO constituents (office_id, full_name, notes)
			VALUES ($1, $2, 'Auto-created from inbound email')
			RETURNING id`, officeID, senderName).Scan(&constituentID)
		if err != nil {
			log.Printf("Error creating constituent: %v", err)
			http.Error(w, "DB Error", 500)
			return
		}

		// Create Contact Record
		_, err = tx.Exec(ctx, `
			INSERT INTO constituent_contacts (office_id, constituent_id, type, value, is_primary)
			VALUES ($1, $2, 'email', $3, true)`, officeID, constituentID, senderEmail)
		if err != nil {
			log.Printf("Error creating contact: %v", err)
			return
		}
	}

// 5. Check Threading (Case ID)
	var caseID *string 

	// Strategy A: Check Email Headers (Standard Threading)
	inReplyTo := email.Header.Get("In-Reply-To")
	if inReplyTo != "" {
		var foundCaseID string
		inReplyToClean := strings.Trim(inReplyTo, "<>")
		
		// Find the message we are replying to
		err := tx.QueryRow(ctx, `
			SELECT case_id FROM messages 
			WHERE office_id = $1 AND message_id_header = $2 
			LIMIT 1`, officeID, inReplyToClean).Scan(&foundCaseID)

		if err == nil {
			caseID = &foundCaseID
		}
	}

	// Strategy B: Check Subject Line (Smart Grouping)
	// If it wasn't a direct reply (Strategy A failed), check if this constituent
	// has an open case with the exact same subject.
	if caseID == nil {
		cleanSubject := cleanSubjectPrefixes(email.Subject) // remove Re:, Fwd:
		var foundCaseID string

		err := tx.QueryRow(ctx, `
			SELECT case_id FROM messages 
			WHERE office_id = $1 
			  AND constituent_id = $2
			  -- This is a fuzzy match: checks if DB subject contains our new subject or vice versa
			  AND (subject ILIKE '%' || $3 || '%' OR $3 ILIKE '%' || subject || '%')
			  AND received_at > NOW() - INTERVAL '30 days'
			ORDER BY received_at DESC 
			LIMIT 1`, officeID, constituentID, cleanSubject).Scan(&foundCaseID)
		if err == nil {
			caseID = &foundCaseID
		}
	}

    // If caseID is still nil here, a new Case row will eventually be created 
    // (depending on how your database handles null case_ids, or you insert a new case here)
	// 6. Insert Message
	var messageID string
	// Use Body (Text) or HTML if text is empty
	snippet := ""
	if len(email.TextBody) > 200 {
		snippet = email.TextBody[:200]
	} else {
		snippet = email.TextBody
	}

	// Save HTML content to Storage (Simulated here, you might want to save to DB column instead if small)
	// For this architecture, we will save the raw HTML/Text to DB to make search easier
	// based on your v1.1 schema update.

	err = tx.QueryRow(ctx, `
		INSERT INTO messages (
			office_id, case_id, direction, channel,
			subject, snippet, body_search_text, message_id_header, in_reply_to_header, received_at
		) VALUES ($1, $2, 'inbound', 'email', $3, $4, $5, $6, $7, NOW())
		RETURNING id`,
		officeID, caseID, email.Subject, snippet, email.TextBody,
		strings.Trim(email.Header.Get("Message-ID"), "<>"), inReplyTo,
	).Scan(&messageID)

	if err != nil {
		log.Printf("Error inserting message: %v", err)
		http.Error(w, "DB Error", 500)
		return
	}

	// 7. Handle Attachments
	for _, attach := range email.Attachments {
		// Security: Validate attachment content type against whitelist
		if !isAllowedAttachmentType(attach.ContentType) {
			log.Printf("WARNING: Skipping attachment '%s' with disallowed content type: %s", attach.Filename, attach.ContentType)
			continue
		}

		// Generate path: office_id/message_id/filename
		storagePath := fmt.Sprintf("%s/%s/%s", officeID, messageID, attach.Filename)

		// Upload to Supabase Storage (REST)
		if err := uploadToStorage(storagePath, attach.Data, attach.ContentType); err != nil {
			log.Printf("Failed to upload attachment %s: %v", attach.Filename, err)
			continue // Don't fail the whole email for a bad attachment
		}

		// Record in DB
		_, err = tx.Exec(ctx, `
			INSERT INTO attachments (office_id, message_id, filename, mime_type, storage_path)
			VALUES ($1, $2, $3, $4, $5)`,
			officeID, messageID, attach.Filename, attach.ContentType, storagePath,
		)
	}

	// 8. Log Recipients
	// Add the sender (From)
	tx.Exec(ctx, `INSERT INTO message_recipients (office_id, message_id, recipient_type, email_address, name, constituent_id) VALUES ($1, $2, 'from', $3, $4, $5)`, officeID, messageID, senderEmail, senderName, constituentID)
	// Add the receiver (To)
	tx.Exec(ctx, `INSERT INTO message_recipients (office_id, message_id, recipient_type, email_address, name) VALUES ($1, $2, 'to', $3, $4)`, officeID, messageID, recipientEmail, "")

	if err := tx.Commit(ctx); err != nil {
		log.Printf("Commit failed: %v", err)
		http.Error(w, "Commit failed", 500)
		return
	}

	log.Printf("Successfully processed email from %s to %s (message_id: %s)", senderEmail, recipientEmail, messageID)
	w.WriteHeader(200)
	w.Write([]byte("Processed"))
}

// uploadToStorage uses standard HTTP to upload to Supabase Storage
func uploadToStorage(path string, data io.Reader, contentType string) error {
	url := fmt.Sprintf("%s/storage/v1/object/%s/%s", config.SupabaseUrl, config.StorageBucket, path)

	// Supabase Storage expects raw body for binary uploads
	req, err := http.NewRequest("POST", url, data)
	if err != nil {
		return err
	}

	req.Header.Set("Authorization", "Bearer "+config.SupabaseKey)
	req.Header.Set("Content-Type", contentType)

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("storage error %d: %s", resp.StatusCode, string(body))
	}

	return nil
}

func cleanSubjectPrefixes(subject string) string {
	subject = strings.TrimSpace(subject)
	lower := strings.ToLower(subject)
	
	// prefixes to strip
	prefixes := []string{"re:", "fwd:", "fw:", "reply:"}
	
	for _, p := range prefixes {
		if strings.HasPrefix(lower, p) {
			return cleanSubjectPrefixes(subject[len(p):])
		}
	}
	return subject
}