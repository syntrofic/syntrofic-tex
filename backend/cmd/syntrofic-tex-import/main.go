package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/legacyimport"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
)

type projectIDs []string

func (p *projectIDs) String() string { return fmt.Sprint([]string(*p)) }
func (p *projectIDs) Set(id string) error {
	*p = append(*p, id)
	return nil
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, output io.Writer) error {
	flags := flag.NewFlagSet("syntrofic-tex-import", flag.ContinueOnError)
	source := flags.String("source", "", "stable source instance name for tracking imports")
	mongoDB := flags.String("mongo-db", "sharelatex", "Ayakaleaf database name")
	data := flags.String("data", "", "root of the read-only upstream data copy")
	users := flags.String("users", "", "JSON object mapping upstream user IDs to existing Syntrofic user IDs")
	historyAuthors := flags.String("postgres-history-authors", "", "optional JSON map of older numeric history author IDs to Syntrofic user IDs")
	apply := flags.Bool("apply", false, "write projects to PostgreSQL; the default is a read-only dry run")
	var selected projectIDs
	flags.Var(&selected, "project", "upstream project ID; repeat to select multiple projects")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() > 0 || *source == "" || *mongoDB == "" || *data == "" || *users == "" {
		return errors.New("use -source, -data and -users; see -help")
	}
	issuer, mongoURI, postgresURI := os.Getenv("SYNTROFIC_TEX_OIDC_ISSUER"), os.Getenv("SYNTROFIC_TEX_SOURCE_MONGO_URI"), os.Getenv("SYNTROFIC_TEX_DATABASE_URL")
	if issuer == "" || mongoURI == "" || postgresURI == "" {
		return errors.New("set SYNTROFIC_TEX_OIDC_ISSUER, SYNTROFIC_TEX_SOURCE_MONGO_URI and SYNTROFIC_TEX_DATABASE_URL")
	}
	historyURI := os.Getenv("SYNTROFIC_TEX_SOURCE_HISTORY_POSTGRES_URL")
	if *historyAuthors != "" && historyURI == "" {
		return errors.New("set SYNTROFIC_TEX_SOURCE_HISTORY_POSTGRES_URL for a numeric history author mapping")
	}
	var aliases map[string]string
	if *historyAuthors != "" {
		var err error
		aliases, err = readMapping(*historyAuthors)
		if err != nil {
			return fmt.Errorf("read numeric history author mapping: %w", err)
		}
	}
	mapping, err := readMapping(*users)
	if err != nil {
		return err
	}
	files, err := os.OpenRoot(*data)
	if err != nil {
		return errors.New("open upstream data copy")
	}
	defer files.Close()
	mongoClient, err := mongo.Connect(options.Client().ApplyURI(mongoURI))
	if err != nil {
		return errors.New("invalid SYNTROFIC_TEX_SOURCE_MONGO_URI")
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = mongoClient.Disconnect(cleanup)
	}()
	if err := mongoClient.Ping(ctx, readpref.Primary()); err != nil {
		return errors.New("connect to source MongoDB")
	}
	pg, err := postgres.Open(postgresURI)
	if err != nil {
		return err
	}
	defer pg.Close()
	var images *projects.ImageStore
	if url := os.Getenv("SYNTROFIC_TEX_IMAGE_SERVICE_URL"); url != "" {
		images, err = projects.NewImageStore(url, os.Getenv("SYNTROFIC_TEX_IMAGE_SERVICE_NAME"), os.Getenv("SYNTROFIC_TEX_IMAGE_SERVICE_PASSWORD"))
		if err != nil {
			return err
		}
	}
	projectService := projects.NewWithImageStore(pg, images)
	if err := projectService.ConfigureSharing(os.Getenv("SYNTROFIC_TEX_SHARING_KEY"), projects.InvitationMailConfig{}, nil); err != nil {
		return err
	}
	service, err := legacyimport.New(mongoClient.Database(*mongoDB), files, pg, projectService, *source, issuer, mapping)
	if err != nil {
		return err
	}
	if historyURI != "" {
		oldHistory, err := postgres.Open(historyURI)
		if err != nil {
			return errors.New("invalid SYNTROFIC_TEX_SOURCE_HISTORY_POSTGRES_URL")
		}
		defer oldHistory.Close()
		if err := oldHistory.PingContext(ctx); err != nil {
			return errors.New("connect to source PostgreSQL history")
		}
		if err := service.ConfigurePostgresHistory(oldHistory, aliases); err != nil {
			return err
		}
	}
	if *apply {
		logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
		if err := postgres.Migrate(ctx, pg, logger); err != nil {
			return err
		}
	}
	ids, err := legacyimport.Projects(ctx, mongoClient.Database(*mongoDB), selected)
	if err != nil {
		return err
	}
	out := json.NewEncoder(output)
	var failedProjects, failedAccounts int
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		result, err := service.Run(ctx, id, *apply)
		if err != nil {
			failedProjects++
			result.Status, result.Error = "failed", err.Error()
		}
		if err := out.Encode(result); err != nil {
			return err
		}
	}
	accounts := service.Accounts()
	for _, source := range accounts {
		if err := ctx.Err(); err != nil {
			return err
		}
		result, err := service.RunAccount(ctx, source, *apply)
		if err != nil {
			failedAccounts++
			result.Status, result.Error = "failed", err.Error()
		}
		if err := out.Encode(result); err != nil {
			return err
		}
	}
	if failedProjects != 0 || failedAccounts != 0 {
		return fmt.Errorf("%d of %d projects and %d of %d mapped account settings failed", failedProjects, len(ids), failedAccounts, len(accounts))
	}
	return nil
}

func readMapping(path string) (map[string]string, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, errors.New("open user mapping")
	}
	defer file.Close()
	decoder := json.NewDecoder(file)
	start, err := decoder.Token()
	if err != nil || start != json.Delim('{') {
		return nil, errors.New("user mapping must be a JSON object of user IDs")
	}
	result := make(map[string]string)
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return nil, errors.New("invalid user mapping key")
		}
		id, ok := key.(string)
		if !ok {
			return nil, errors.New("invalid user mapping key")
		}
		if _, exists := result[id]; exists {
			return nil, errors.New("duplicate user mapping key")
		}
		var value string
		if err := decoder.Decode(&value); err != nil {
			return nil, errors.New("invalid user mapping value")
		}
		result[id] = value
	}
	end, err := decoder.Token()
	if err != nil || end != json.Delim('}') || decoder.Decode(new(any)) != io.EOF {
		return nil, errors.New("invalid user mapping JSON")
	}
	return result, nil
}
