# Casework Ingest Bot

A lightweight Go service that receives emails from Stalwart Mail Server and ingests them into a Supabase database for MP constituent casework management.

## Architecture

This bot serves as the ingestion pipeline between your Stalwart email server and your Supabase-backed casework management system. It:

1. Receives emails via HTTP POST from Stalwart (triggered by Sieve filters)
2. Parses email content, headers, and attachments
3. Identifies the tenant (MP office) based on recipient domain
4. Creates or finds constituents based on sender email
5. Handles email threading using Message-ID and In-Reply-To headers
6. Uploads attachments to Supabase Storage
7. Stores all data in Postgres with proper multi-tenancy isolation

## Project Structure

```
casework-ingest/
├── Dockerfile          # Multi-stage Docker build
├── go.mod             # Go module dependencies
├── go.sum             # Dependency checksums
├── main.go            # Main application code
└── README.md          # This file
```

## Prerequisites

### 1. Database Setup

Before deploying the bot, create a dedicated database role with minimal permissions:

```sql
-- Create a role for the bot
CREATE ROLE "ingest_bot" NOINHERIT LOGIN PASSWORD 'YOUR_STRONG_DB_PASSWORD_HERE';

-- Grant access to necessary schemas
GRANT USAGE ON SCHEMA public TO "ingest_bot";

-- Grant specific table access
GRANT SELECT ON offices TO "ingest_bot";
GRANT SELECT, INSERT ON constituents TO "ingest_bot";
GRANT SELECT, INSERT ON constituent_contacts TO "ingest_bot";
GRANT SELECT, INSERT, UPDATE ON messages TO "ingest_bot";
GRANT SELECT, INSERT ON attachments TO "ingest_bot";
GRANT SELECT, INSERT ON message_recipients TO "ingest_bot";
GRANT SELECT ON cases TO "ingest_bot";

-- Allow usage of sequences for IDs
GRANT ALL ON ALL SEQUENCES IN SCHEMA public TO "ingest_bot";
```

### 2. Supabase Storage Bucket

Create a storage bucket named `email-assets` in your Supabase project:

1. Go to Storage in Supabase Dashboard
2. Create new bucket: `email-assets`
3. Set appropriate permissions (RLS policies)

### 3. Environment Variables

The bot requires the following environment variables:

- `DATABASE_URL`: Postgres connection string using the `ingest_bot` role
  - Format: `postgres://ingest_bot:PASSWORD@your-host:5432/postgres`
- `SUPABASE_URL`: Your Supabase project URL (e.g., `https://xyz.supabase.co`)
- `SUPABASE_SERVICE_ROLE_KEY`: Service role key for storage uploads (bypasses RLS)
- `INGEST_SECRET`: Shared secret token for authenticating requests from Stalwart

## Local Development

### Install Dependencies

```bash
go mod download
```

### Run Locally

```bash
# Set environment variables
export DATABASE_URL="postgres://ingest_bot:password@localhost:5432/postgres"
export SUPABASE_URL="https://your-project.supabase.co"
export SUPABASE_SERVICE_ROLE_KEY="your-service-role-key"
export INGEST_SECRET="your-secret-token"

# Run the bot
go run main.go
```

### Test the Endpoint

```bash
# Health check
curl http://localhost:8080/health

# Test ingestion (requires valid EML file)
curl -X POST http://localhost:8080/ingest \
  -H "X-Ingest-Token: your-secret-token" \
  -H "Content-Type: message/rfc822" \
  --data-binary @test-email.eml
```

## Deployment on Dokploy

### 1. Create the Application

1. Go to Dokploy dashboard
2. Create new Application
3. Select "Git Repository" as source
4. Point to your repository

### 2. Configure Environment Variables

Add the following in Dokploy's environment settings:

```
DATABASE_URL=postgres://ingest_bot:PASSWORD@your-supabase-db-host:5432/postgres
SUPABASE_URL=https://xyz.supabase.co
SUPABASE_SERVICE_ROLE_KEY=eyJ...your-key
INGEST_SECRET=super-secret-random-string-123
```

### 3. Network Configuration

- Expose port `8080` internally
- If Stalwart is in the same Docker network, use the service name (e.g., `casework-ingest`)
- Otherwise, configure appropriate network routing

### 4. Deploy

Dokploy will automatically:
1. Build the Docker image using the Dockerfile
2. Deploy the container
3. Expose the service on the configured port

## Stalwart Configuration

Configure Stalwart to forward emails to the bot using a Sieve filter:

### Global Inbound Filter

Create a Sieve script in Stalwart (Settings → Filters → Create New "Global Inbound"):

```sieve
require ["vnd.stalwart.execute", "variables", "envelope", "copy"];

# Define your Shared Secret (must match INGEST_SECRET env var)
set "token" "super-secret-random-string-123";

# Check if email is for one of your tenant domains
if address :domain "to" ["office-jane.mp", "office-bob.mp"] {

    # Send to the Go Bot
    # Note: URL depends on your network setup
    # - Same Docker network: http://casework-ingest:8080/ingest
    # - Different network: http://your-host:8080/ingest
    execute :url "http://casework-ingest:8080/ingest"
            :method "POST"
            :header "X-Ingest-Token" "${token}";
}
```

## Email Flow

1. **Constituent sends email** → `help@office-jane.mp`
2. **Stalwart receives** and processes through Sieve filter
3. **Sieve filter triggers** → HTTP POST to `/ingest` endpoint
4. **Bot processes**:
   - Authenticates request using `X-Ingest-Token`
   - Parses email (headers, body, attachments)
   - Looks up office by recipient domain (`office-jane.mp`)
   - Finds or creates constituent by sender email
   - Checks for threading (reply detection)
   - Uploads attachments to Supabase Storage
   - Inserts message and related records in database
5. **Frontend updates** via Supabase Realtime subscriptions
6. **Bot responds** with HTTP 200 (Stalwart marks as delivered)

## Security Considerations

1. **Token Authentication**: All requests must include the correct `X-Ingest-Token` header
2. **Database Isolation**: The `ingest_bot` role has minimal permissions
3. **No RLS Bypass**: The bot uses the service role key only for storage uploads
4. **Multi-tenancy**: All queries include `office_id` for proper tenant isolation
5. **Input Validation**: Email parsing errors are caught and logged

## Monitoring

### Health Check

The bot exposes a `/health` endpoint for monitoring:

```bash
curl http://casework-ingest:8080/health
```

### Logs

The bot logs important events:
- Successful email processing
- Failed authentication attempts
- Database errors
- Attachment upload failures

View logs in Dokploy or using Docker:

```bash
docker logs casework-ingest
```

## Troubleshooting

### Email Not Appearing in Database

1. Check Stalwart logs to verify the email was forwarded
2. Check bot logs for errors
3. Verify the recipient domain exists in the `offices` table
4. Confirm `INGEST_SECRET` matches between Stalwart and bot

### Attachments Not Uploading

1. Verify `SUPABASE_SERVICE_ROLE_KEY` is correct
2. Check that the `email-assets` bucket exists
3. Review Supabase Storage logs
4. Ensure network connectivity to Supabase

### Database Connection Issues

1. Verify `DATABASE_URL` is correct
2. Check that `ingest_bot` role exists and has correct permissions
3. Test connection from the container:
   ```bash
   docker exec -it casework-ingest sh
   apk add postgresql-client
   psql $DATABASE_URL
   ```

## License

Proprietary - for use in MP casework management systems.
