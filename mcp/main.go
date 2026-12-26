// video-back : serveur MCP (stdio) en lecture seule pour le video-orchestrator.
//
// Attention : stdout est le canal du protocole MCP. Rien d'autre ne doit y écrire :
// les messages de diagnostic passent par le package log, qui écrit sur stderr.
package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	defaultAPIURL = "http://localhost:8181"
	defaultLines  = 100
	maxLines      = 500
	// "2026-12-26T14:00:03.000000000Z" : horodatage de docker logs --timestamps
	timestampLen = 30
)

var services = []string{"video_orchestrator", "video_segmenter"}

// runDockerLogs est une variable pour pouvoir la remplacer dans les tests.
var runDockerLogs = func(ctx context.Context, service string, lines int) (stdout, stderr string, err error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	var out, errOut bytes.Buffer
	cmd := exec.CommandContext(ctx, "docker", "logs", "--timestamps", "--tail", strconv.Itoa(lines), service)
	cmd.Stdout = &out
	cmd.Stderr = &errOut

	// docker logs renvoie le stdout du conteneur sur stdout et son stderr sur stderr :
	// on récupère les deux, l'erreur de la commande elle-même est traitée plus bas.
	err = cmd.Run()
	return out.String(), errOut.String(), err
}

type getJobArgs struct {
	ID int64 `json:"id" jsonschema:"identifiant du job (entier positif)"`
}

type getLogsArgs struct {
	Service  string `json:"service" jsonschema:"video_orchestrator ou video_segmenter"`
	Lines    int    `json:"lines,omitempty" jsonschema:"nombre de lignes lues, de 1 a 500 (defaut 100)"`
	Contains string `json:"contains,omitempty" jsonschema:"ne garder que les lignes contenant ce texte, par exemple un job_id"`
}

func result(text string, isError bool) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: text}},
		IsError: isError,
	}
}

func newGetJob(apiURL string, client *http.Client) mcp.ToolHandlerFor[getJobArgs, any] {
	return func(ctx context.Context, _ *mcp.CallToolRequest, args getJobArgs) (*mcp.CallToolResult, any, error) {
		if args.ID <= 0 {
			return result("id doit etre un entier positif", true), nil, nil
		}

		url := fmt.Sprintf("%s/jobs/%d", apiURL, args.ID)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return result(fmt.Sprintf("requete invalide : %v", err), true), nil, nil
		}

		resp, err := client.Do(req)
		if err != nil {
			return result(fmt.Sprintf("API injoignable (%s) : %v", apiURL, err), true), nil, nil
		}
		defer resp.Body.Close()

		body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err != nil {
			return result(fmt.Sprintf("lecture de la reponse impossible : %v", err), true), nil, nil
		}

		text := strings.TrimSpace(string(body))
		if resp.StatusCode != http.StatusOK {
			return result(fmt.Sprintf("HTTP %d : %s", resp.StatusCode, text), true), nil, nil
		}

		return result(text, false), nil, nil
	}
}

// mergeLogs fusionne stdout et stderr dans l'ordre chronologique (grâce à l'horodatage
// ajouté par docker) puis ne garde que les lignes contenant 'contains' s'il est renseigné.
func mergeLogs(stdout, stderr, contains string) []string {
	var lines []string
	for _, line := range strings.Split(stdout+"\n"+stderr, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if contains != "" && !strings.Contains(line, contains) {
			continue
		}
		lines = append(lines, line)
	}

	prefix := func(s string) string { return s[:min(len(s), timestampLen)] }
	sort.SliceStable(lines, func(i, j int) bool { return prefix(lines[i]) < prefix(lines[j]) })

	return lines
}

func getLogs(ctx context.Context, _ *mcp.CallToolRequest, args getLogsArgs) (*mcp.CallToolResult, any, error) {
	if !slices.Contains(services, args.Service) {
		return result(fmt.Sprintf("service inconnu %q, valeurs possibles : %s", args.Service, strings.Join(services, ", ")), true), nil, nil
	}

	lines := args.Lines
	if lines == 0 {
		lines = defaultLines
	}
	if lines < 1 || lines > maxLines {
		return result(fmt.Sprintf("lines doit etre compris entre 1 et %d", maxLines), true), nil, nil
	}
	if len(args.Contains) > 100 {
		return result("contains est limite a 100 caracteres", true), nil, nil
	}

	stdout, stderr, err := runDockerLogs(ctx, args.Service, lines)
	if err != nil {
		return result(fmt.Sprintf("docker logs a echoue pour %s : %v\n%s", args.Service, err, strings.TrimSpace(stderr)), true), nil, nil
	}

	merged := mergeLogs(stdout, stderr, args.Contains)
	if len(merged) == 0 {
		return result("(aucune ligne)", false), nil, nil
	}

	return result(strings.Join(merged, "\n"), false), nil, nil
}

func newServer(apiURL string) *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{Name: "video-back", Version: "0.1.0"}, nil)

	mcp.AddTool(server, &mcp.Tool{
		Name: "get_job",
		Description: "Etat d'un job video du video-orchestrator : id, nom du fichier et statut " +
			"(PENDING, PROCESSING, DONE ou FAILED).",
	}, newGetJob(apiURL, &http.Client{Timeout: 5 * time.Second}))

	mcp.AddTool(server, &mcp.Tool{
		Name: "get_logs",
		Description: "Dernieres lignes des logs Docker d'un service (video_orchestrator ou " +
			"video_segmenter), triees par date. 'contains' filtre les lignes parmi les N dernieres " +
			"(par exemple un job_id).",
	}, getLogs)

	return server
}

func main() {
	apiURL := strings.TrimRight(os.Getenv("VIDEO_API_URL"), "/")
	if apiURL == "" {
		apiURL = defaultAPIURL
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	log.Printf("video-back pret (API: %s)", apiURL)

	if err := newServer(apiURL).Run(ctx, &mcp.StdioTransport{}); err != nil && ctx.Err() == nil {
		log.Fatalf("serveur arrete : %v", err)
	}
}
