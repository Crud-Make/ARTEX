// Command artex-chat is a terminal chat client for the ARTEX backend's main
// agent. It logs in, picks (or creates) a task, then loops: you type a
// message, it streams the agent's live activity (thinking/tool use/results)
// to the terminal, and pauses to let you approve or deny any intercepted
// action, without ever leaving the terminal.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/term"
)

const (
	defaultAddr   = "http://127.0.0.1:8787"
	tokenFileName = "jwt"
	tokenDirName  = ".artex"
)

// ---- ANSI colors (kept simple, no dependency) ----

const (
	ansiReset  = "\x1b[0m"
	ansiDim    = "\x1b[2m"
	ansiGray   = "\x1b[90m"
	ansiCyan   = "\x1b[36m"
	ansiYellow = "\x1b[33m"
	ansiGreen  = "\x1b[32m"
	ansiRed    = "\x1b[31m"
	ansiBold   = "\x1b[1m"
)

func colorize(code, s string) string {
	if os.Getenv("NO_COLOR") != "" {
		return s
	}
	return code + s + ansiReset
}

// ---- output / stdin serialization ----

var outMu sync.Mutex

func printLine(a ...any) {
	outMu.Lock()
	defer outMu.Unlock()
	fmt.Println(a...)
}

func printf(format string, a ...any) {
	outMu.Lock()
	defer outMu.Unlock()
	fmt.Printf(format, a...)
}

// ---- API client ----

type apiError struct {
	Status int
	Msg    string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("HTTP %d: %s", e.Status, e.Msg)
}

type client struct {
	addr  string
	token string
	// hc is for short request/response calls (login, task CRUD, intercept
	// decide/poll): a 30s deadline catches a hung connection without ever
	// hitting a real turn.
	hc *http.Client
	// streamHC is for the long-lived SSE activity stream only. http.Client's
	// Timeout covers the whole round trip including reading the body, so
	// reusing hc here would kill the stream ~30s into any agent turn that
	// takes longer than that (turns routinely run minutes). No Timeout here;
	// cancellation is via the context passed to openStream (Ctrl+C, turn end).
	streamHC *http.Client
}

func newClient(addr string) *client {
	addr = strings.TrimRight(addr, "/")
	return &client{
		addr:     addr,
		hc:       &http.Client{Timeout: 30 * time.Second},
		streamHC: &http.Client{},
	}
}

// doJSON performs a JSON request. body may be nil. out may be nil (response
// discarded after status check). It does not set a timeout on the request
// context itself — callers pass ctx for cancellation (e.g. Ctrl+C).
func (c *client) doJSON(ctx context.Context, method, path string, body, out any) error {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("encode request: %w", err)
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.addr+path, rdr)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return fmt.Errorf("connecting to %s: %w", c.addr, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("reading response: %w", err)
	}
	if resp.StatusCode >= 400 {
		msg := strings.TrimSpace(string(raw))
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &e) == nil && e.Error != "" {
			msg = e.Error
		}
		return &apiError{Status: resp.StatusCode, Msg: msg}
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("decode response: %w", err)
		}
	}
	return nil
}

// openStream opens the activity SSE stream for a task from the given cursor.
// Caller must close the returned response body.
func (c *client) openStream(ctx context.Context, taskID string, since int64) (*http.Response, error) {
	u := fmt.Sprintf("%s/api/exploration/activity/stream?task=%s&since=%d",
		c.addr, taskID, since)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := c.streamHC.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != 200 {
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return nil, &apiError{Status: resp.StatusCode, Msg: strings.TrimSpace(string(raw))}
	}
	return resp, nil
}

// ---- DTOs (subset of server/dto.go fields the CLI needs) ----

type taskDTO struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Goal        string `json:"goal"`
	Status      string `json:"status"`
	CreatedAt   string `json:"created_at"`
}

type tasksResp struct {
	Tasks  []taskDTO `json:"tasks"`
	Active string    `json:"active"`
}

type llmProfileDTO struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Format string `json:"format"`
	Model  string `json:"model"`
}

type profilesResp struct {
	Profiles []llmProfileDTO `json:"profiles"`
}

type createTaskReq struct {
	Description   string  `json:"description"`
	Goal          string  `json:"goal"`
	LLMProfileIDs []int64 `json:"llm_profile_ids,omitempty"`
}

type chatReq struct {
	Message string `json:"message"`
}

type chatAccepted struct {
	Status string `json:"status"`
	Mode   string `json:"mode"`
}

type chatRuleReply struct {
	Reply string `json:"reply"`
	Mode  string `json:"mode"`
}

type activityHistoryResp struct {
	SnapshotCursor int64 `json:"snapshot_cursor"`
}

type activityEvent struct {
	Seq     int64  `json:"seq"`
	Worker  string `json:"worker"`
	Kind    string `json:"kind"`
	Tool    string `json:"tool"`
	IsError bool   `json:"is_error"`
	Summary string `json:"summary"`
}

type riskReport struct {
	Score   int      `json:"score"`
	Level   string   `json:"level"`
	Reasons []string `json:"reasons"`
}

type pendingIntercept struct {
	ID        int64           `json:"id"`
	TaskID    *string         `json:"task_id"`
	AgentName string          `json:"agent_name"`
	ToolName  string          `json:"tool_name"`
	ToolInput json.RawMessage `json:"tool_input"`
	Status    string          `json:"status"`
	Reason    string          `json:"reason"`
	Risk      riskReport      `json:"risk"`
}

type pendingResp struct {
	Pending []pendingIntercept `json:"pending"`
}

// ---- token cache ----

func tokenPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, tokenDirName, tokenFileName), nil
}

func loadCachedToken() string {
	p, err := tokenPath()
	if err != nil {
		return ""
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func saveToken(tok string) error {
	p, err := tokenPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	return os.WriteFile(p, []byte(tok), 0o600)
}

// ---- stdin line reading ----

var stdin = bufio.NewReader(os.Stdin)

func readLine(prompt string) (string, error) {
	outMu.Lock()
	fmt.Print(prompt)
	outMu.Unlock()
	line, err := stdin.ReadString('\n')
	if err != nil {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

func readPassword(prompt string) (string, error) {
	outMu.Lock()
	fmt.Print(prompt)
	outMu.Unlock()
	b, err := term.ReadPassword(int(syscall.Stdin))
	fmt.Println()
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// ---- login ----

func login(ctx context.Context, c *client) error {
	printLine(colorize(ansiBold, "Login no ARTEX") + colorize(ansiGray, " (usuário: ARTEX)"))
	for {
		pw, err := readPassword("Senha: ")
		if err != nil {
			return fmt.Errorf("lendo senha: %w", err)
		}
		if pw == "" {
			printLine(colorize(ansiRed, "Senha vazia, tente novamente."))
			continue
		}
		var out struct {
			Token string `json:"token"`
		}
		err = c.doJSON(ctx, http.MethodPost, "/api/auth/login", map[string]string{
			"username": "ARTEX", "password": pw,
		}, &out)
		if err != nil {
			var ae *apiError
			if errors.As(err, &ae) && (ae.Status == 401 || ae.Status == 403) {
				printLine(colorize(ansiRed, "Falha no login: "+ae.Msg))
				continue
			}
			return err
		}
		c.token = out.Token
		if err := saveToken(out.Token); err != nil {
			printLine(colorize(ansiYellow, "Aviso: não consegui salvar o token em ~/.artex/jwt: "+err.Error()))
		}
		printLine(colorize(ansiGreen, "Login ok."))
		return nil
	}
}

// ensureAuth validates a cached token (cheap call to GET /api/tasks) and logs
// in again if it is missing/expired.
func ensureAuth(ctx context.Context, c *client) error {
	if tok := loadCachedToken(); tok != "" {
		c.token = tok
		var out tasksResp
		err := c.doJSON(ctx, http.MethodGet, "/api/tasks", nil, &out)
		if err == nil {
			return nil
		}
		var ae *apiError
		if !errors.As(err, &ae) || ae.Status != 401 {
			// network/server error unrelated to auth: surface it rather than
			// silently falling through to a login prompt.
			return err
		}
		printLine(colorize(ansiYellow, "Sessão salva expirou, é preciso logar de novo."))
	}
	return login(ctx, c)
}

// ---- task selection ----

func listTasks(ctx context.Context, c *client) ([]taskDTO, error) {
	var out tasksResp
	if err := c.doJSON(ctx, http.MethodGet, "/api/tasks", nil, &out); err != nil {
		return nil, err
	}
	return out.Tasks, nil
}

func listProfiles(ctx context.Context, c *client) ([]llmProfileDTO, error) {
	var out profilesResp
	if err := c.doJSON(ctx, http.MethodGet, "/api/llm/profiles", nil, &out); err != nil {
		return nil, err
	}
	return out.Profiles, nil
}

func chooseProfile(ctx context.Context, c *client) (int64, error) {
	profiles, err := listProfiles(ctx, c)
	if err != nil {
		return 0, fmt.Errorf("listando perfis de LLM: %w", err)
	}
	if len(profiles) == 0 {
		return 0, errors.New("nenhum perfil de LLM configurado no servidor. " +
			"Configure pelo menos um em Configurações > LLM na interface web do ARTEX antes de criar uma tarefa")
	}
	if len(profiles) == 1 {
		p := profiles[0]
		printf("Usando o único perfil de LLM disponível: %s (%s, modelo %s)\n", p.Name, p.Format, p.Model)
		id, _ := strconv.ParseInt(p.ID, 10, 64)
		return id, nil
	}
	printLine("Perfis de LLM disponíveis:")
	for i, p := range profiles {
		printf("  [%d] %s — %s / %s\n", i+1, p.Name, p.Format, p.Model)
	}
	for {
		ans, err := readLine("Escolha o número do perfil: ")
		if err != nil {
			return 0, err
		}
		n, err := strconv.Atoi(strings.TrimSpace(ans))
		if err != nil || n < 1 || n > len(profiles) {
			printLine(colorize(ansiRed, "Opção inválida."))
			continue
		}
		id, _ := strconv.ParseInt(profiles[n-1].ID, 10, 64)
		return id, nil
	}
}

const targetlessMarker = "[targetless]"

func createTask(ctx context.Context, c *client) (*taskDTO, error) {
	desc, err := readLine("Descrição curta da tarefa: ")
	if err != nil {
		return nil, err
	}
	desc = strings.TrimSpace(desc)
	if desc == "" {
		desc = "Tarefa sem nome"
	}
	hasTarget, err := readLine("Essa tarefa tem um alvo real de rede/URL (host/IP/domínio)? [s/N]: ")
	if err != nil {
		return nil, err
	}
	hasTarget = strings.ToLower(strings.TrimSpace(hasTarget))
	var goal string
	if hasTarget == "s" || hasTarget == "sim" || hasTarget == "y" || hasTarget == "yes" {
		goal, err = readLine("Objetivo (inclua a URL/host/IP alvo e o critério de sucesso): ")
		if err != nil {
			return nil, err
		}
		goal = strings.TrimSpace(goal)
	} else {
		goal = desc
		if !strings.Contains(goal, targetlessMarker) {
			goal += " " + targetlessMarker
		}
		if !strings.Contains(desc, targetlessMarker) {
			desc += " " + targetlessMarker
		}
	}

	profileID, err := chooseProfile(ctx, c)
	if err != nil {
		return nil, err
	}

	var out taskDTO
	err = c.doJSON(ctx, http.MethodPost, "/api/tasks", createTaskReq{
		Description:   desc,
		Goal:          goal,
		LLMProfileIDs: []int64{profileID},
	}, &out)
	if err != nil {
		var ae *apiError
		if errors.As(err, &ae) && ae.Status == 400 {
			return nil, fmt.Errorf("servidor recusou a tarefa: %s", ae.Msg)
		}
		return nil, err
	}
	return &out, nil
}

func selectTask(ctx context.Context, c *client) (*taskDTO, error) {
	tasks, err := listTasks(ctx, c)
	if err != nil {
		return nil, fmt.Errorf("listando tarefas: %w", err)
	}
	const showLast = 10
	shown := tasks
	if len(shown) > showLast {
		shown = shown[:showLast]
	}
	if len(shown) == 0 {
		printLine("Nenhuma tarefa existente ainda.")
		return createTask(ctx, c)
	}
	printLine("Tarefas recentes:")
	for i, t := range shown {
		name := t.Name
		if name == "" {
			name = t.Description
		}
		printf("  [%d] #%s (%s) %s\n", i+1, t.ID, t.Status, truncate(name, 70))
	}
	printLine("  [n] Nova tarefa")
	for {
		ans, err := readLine("Escolha o número da tarefa ou 'n' para criar uma nova: ")
		if err != nil {
			return nil, err
		}
		ans = strings.TrimSpace(strings.ToLower(ans))
		if ans == "n" || ans == "" {
			return createTask(ctx, c)
		}
		n, err := strconv.Atoi(ans)
		if err != nil || n < 1 || n > len(shown) {
			printLine(colorize(ansiRed, "Opção inválida."))
			continue
		}
		return &shown[n-1], nil
	}
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// ---- intercept approval polling (runs only while a turn is in flight) ----

func pollIntercepts(ctx context.Context, c *client, taskID string, handled map[int64]bool, handledMu *sync.Mutex) {
	ticker := time.NewTicker(1500 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			var out pendingResp
			if err := c.doJSON(ctx, http.MethodGet, "/api/intercept/pending", nil, &out); err != nil {
				continue // transient; next tick retries
			}
			for _, p := range out.Pending {
				if p.Status != "pending" {
					continue
				}
				if p.TaskID == nil || *p.TaskID != taskID {
					continue
				}
				handledMu.Lock()
				already := handled[p.ID]
				if !already {
					handled[p.ID] = true
				}
				handledMu.Unlock()
				if already {
					continue
				}
				handleInterceptApproval(ctx, c, p)
			}
		}
	}
}

func handleInterceptApproval(ctx context.Context, c *client, p pendingIntercept) {
	outMu.Lock()
	fmt.Println()
	fmt.Println(colorize(ansiYellow+ansiBold, "⚠ Pedido de aprovação pendente"))
	fmt.Printf("  agente: %s\n", p.AgentName)
	fmt.Printf("  ferramenta: %s\n", p.ToolName)
	fmt.Printf("  risco: %s (score %d)\n", p.Risk.Level, p.Risk.Score)
	if len(p.Risk.Reasons) > 0 {
		fmt.Printf("  motivos: %s\n", strings.Join(p.Risk.Reasons, "; "))
	}
	if p.Reason != "" {
		fmt.Printf("  observação: %s\n", p.Reason)
	}
	fmt.Printf("  entrada: %s\n", truncate(string(p.ToolInput), 500))
	fmt.Print(colorize(ansiBold, "[a]provar / [n]egar > "))
	outMu.Unlock()

	line, err := stdin.ReadString('\n')
	if err != nil {
		printLine(colorize(ansiRed, "Erro lendo decisão, negando por segurança: "+err.Error()))
		line = "n"
	}
	ans := strings.ToLower(strings.TrimSpace(line))
	decision := "denied"
	if ans == "a" || ans == "allow" || ans == "s" || ans == "sim" || ans == "y" || ans == "yes" {
		decision = "allowed"
	}
	err = c.doJSON(ctx, http.MethodPost, fmt.Sprintf("/api/intercept/pending/%d/decide", p.ID), map[string]string{
		"decision": decision,
	}, nil)
	if err != nil {
		printLine(colorize(ansiRed, fmt.Sprintf("Falha ao enviar decisão para #%d: %v", p.ID, err)))
		return
	}
	if decision == "allowed" {
		printLine(colorize(ansiGreen, "Aprovado."))
	} else {
		printLine(colorize(ansiRed, "Negado."))
	}
}

// ---- activity streaming for one chat turn ----

// runTurn sends message to the task's main agent and streams its activity to
// the terminal until the turn's result event (or an error / ctx cancel).
func runTurn(ctx context.Context, c *client, taskID, message string) error {
	var hist activityHistoryResp
	err := c.doJSON(ctx, http.MethodGet,
		fmt.Sprintf("/api/exploration/activity/history?task=%s&session=main&limit=1", taskID),
		nil, &hist)
	if err != nil {
		return fmt.Errorf("obtendo cursor de atividade: %w", err)
	}
	cursor := hist.SnapshotCursor

	var accepted chatAccepted
	rawResp := json.RawMessage{}
	err = c.doJSON(ctx, http.MethodPost, "/api/chat?task="+taskID, chatReq{Message: message}, &rawResp)
	if err != nil {
		return fmt.Errorf("enviando mensagem: %w", err)
	}
	if err := json.Unmarshal(rawResp, &accepted); err != nil {
		return fmt.Errorf("decodificando resposta do chat: %w", err)
	}
	if accepted.Mode == "rule" {
		var rr chatRuleReply
		if err := json.Unmarshal(rawResp, &rr); err == nil && rr.Reply != "" {
			printf("%s %s\n", colorize(ansiCyan+ansiBold, "artex>"), rr.Reply)
		}
		return nil
	}
	if accepted.Mode != "llm" {
		printLine(colorize(ansiYellow, "Resposta inesperada do servidor: "+string(rawResp)))
		return nil
	}

	// Approval polling only runs for the duration of this turn.
	pollCtx, stopPoll := context.WithCancel(ctx)
	defer stopPoll()
	handled := map[int64]bool{}
	var handledMu sync.Mutex
	go pollIntercepts(pollCtx, c, taskID, handled, &handledMu)

	resp, err := c.openStream(ctx, taskID, cursor)
	if err != nil {
		return fmt.Errorf("abrindo stream de atividade: %w", err)
	}
	defer resp.Body.Close()

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 10*1024*1024)
	var dataBuf strings.Builder
	for scanner.Scan() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		line := scanner.Text()
		switch {
		case strings.HasPrefix(line, "data: "):
			dataBuf.WriteString(strings.TrimPrefix(line, "data: "))
		case line == "":
			if dataBuf.Len() == 0 {
				continue
			}
			payload := dataBuf.String()
			dataBuf.Reset()
			var ev activityEvent
			if err := json.Unmarshal([]byte(payload), &ev); err != nil {
				continue
			}
			if ev.Worker != "mainagent" {
				continue
			}
			if done := printActivityEvent(ev); done {
				return nil
			}
		default:
			// ":" comment/ping lines and "id: N" lines are ignored.
		}
	}
	if err := scanner.Err(); err != nil && ctx.Err() == nil {
		return fmt.Errorf("stream de atividade interrompido: %w", err)
	}
	return nil
}

// printActivityEvent renders one SSE activity event and reports whether it
// closes the turn (Kind == "result").
func printActivityEvent(ev activityEvent) bool {
	switch ev.Kind {
	case "user":
		// our own outgoing message, already shown locally.
		return false
	case "usage":
		return false
	case "thinking":
		printf("%s %s\n", colorize(ansiGray, "·thinking·"), colorize(ansiDim, ev.Summary))
	case "tool_use":
		printf("%s %s\n", colorize(ansiCyan, "→ tool"), ev.Summary)
	case "tool_result":
		marker := colorize(ansiGray, "← result")
		if ev.IsError {
			marker = colorize(ansiRed, "← erro")
		}
		printf("%s %s\n", marker, truncate(ev.Summary, 300))
	case "text":
		printf("%s %s\n", colorize(ansiGray, "…"), ev.Summary)
	case "result":
		if ev.IsError {
			printf("%s %s\n", colorize(ansiRed+ansiBold, "artex (erro):"), ev.Summary)
		} else {
			printf("%s %s\n", colorize(ansiCyan+ansiBold, "artex>"), ev.Summary)
		}
		return true
	default:
		printf("%s %s\n", colorize(ansiGray, "["+ev.Kind+"]"), ev.Summary)
	}
	return false
}

// ---- main ----

func main() {
	addr := flag.String("addr", defaultAddr, "endereço base do ARTEX (ex: http://127.0.0.1:8787)")
	flag.Parse()

	// signal.NotifyContext alone is not enough: once a signal is registered,
	// Go no longer kills the process on Ctrl+C by default, and our blocking
	// reads (stdin prompts, password entry) do not watch ctx at all. So we
	// cancel ctx (to abort any in-flight HTTP/SSE call cleanly) AND force-exit
	// shortly after, so Ctrl+C always ends the program promptly even while
	// blocked on a local read.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigCh
		printLine(colorize(ansiYellow, "\nEncerrando..."))
		cancel()
		time.Sleep(400 * time.Millisecond)
		os.Exit(130)
	}()

	c := newClient(*addr)
	if err := ensureAuth(ctx, c); err != nil {
		fmt.Fprintln(os.Stderr, colorize(ansiRed, "Erro de autenticação: "+err.Error()))
		os.Exit(1)
	}

	task, err := selectTask(ctx, c)
	if err != nil {
		fmt.Fprintln(os.Stderr, colorize(ansiRed, "Erro selecionando tarefa: "+err.Error()))
		os.Exit(1)
	}
	name := task.Name
	if name == "" {
		name = task.Description
	}
	printLine(colorize(ansiGreen+ansiBold, fmt.Sprintf("Tarefa ativa: #%s %s", task.ID, name)))
	printLine(colorize(ansiGray, "Digite sua mensagem e pressione Enter. '/sair' ou Ctrl+C para encerrar."))

	for {
		if ctx.Err() != nil {
			break
		}
		msg, err := readLine("> ")
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			fmt.Fprintln(os.Stderr, colorize(ansiRed, "Erro lendo entrada: "+err.Error()))
			break
		}
		msg = strings.TrimSpace(msg)
		if msg == "" {
			continue
		}
		if msg == "/sair" || msg == "/exit" || msg == "/quit" {
			break
		}
		if err := runTurn(ctx, c, task.ID, msg); err != nil {
			if ctx.Err() != nil {
				break
			}
			var ae *apiError
			if errors.As(err, &ae) {
				printLine(colorize(ansiRed, fmt.Sprintf("Erro (%d): %s", ae.Status, ae.Msg)))
			} else {
				printLine(colorize(ansiRed, "Erro: "+err.Error()))
			}
		}
	}
	printLine(colorize(ansiGray, "Até mais."))
}
