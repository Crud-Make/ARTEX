# artex-chat

Cliente de terminal (estilo Claude Code/Codex) para o backend do ARTEX. Você
digita uma instrução em linguagem natural, aperta Enter, acompanha o agente
trabalhando ao vivo (pensamento, uso de ferramentas, resultados) e aprova ou
nega pedidos de risco sem sair do terminal.

## Compilar

Na raiz do repositório:

```sh
go build ./cmd/artex-chat/
```

Isso gera o binário `artex-chat` na raiz. A única dependência externa é
`golang.org/x/term` (só para ler a senha sem eco no terminal); o resto é
stdlib do Go.

## Rodar

O ARTEX precisa já estar no ar (por padrão em `http://127.0.0.1:8787`,
container `artex-artex-1`):

```sh
./artex-chat
# ou, se o ARTEX estiver em outro endereço:
./artex-chat -addr http://SEU_HOST:PORTA
```

Na primeira execução ele pede a senha (usuário é sempre `ARTEX`) e guarda o
token JWT em `~/.artex/jwt` (permissão 600) para não pedir de novo enquanto
for válido (7 dias). Se o token salvo expirar, ele pede login automaticamente.

Depois do login:

1. Escolhe uma tarefa existente (lista as últimas) ou cria uma nova.
   - Ao criar, pergunta uma descrição curta e se a tarefa tem um alvo real de
     rede/URL. Se não tiver, aplica automaticamente o marcador `[targetless]`
     exigido pelo servidor para tarefas sem alvo.
   - Pergunta qual perfil de LLM usar (lista os perfis cadastrados no ARTEX;
     se só houver um, usa direto). Se não houver nenhum perfil configurado,
     avisa claramente e não tenta adivinhar — configure um pela interface web
     primeiro.
2. Entra no loop de chat: você digita uma mensagem, ela é enviada como uma
   nova rodada do agente principal daquela tarefa, e a CLI mostra ao vivo
   cada passo (pensamento, chamada de ferramenta, resultado) até a resposta
   final.
3. Enquanto uma rodada está em andamento, a CLI também fica de olho em
   pedidos de aprovação pendentes daquela tarefa (`/api/intercept/pending`).
   Se aparecer um, ela pausa a exibição, mostra a ferramenta/risco/entrada e
   pergunta `[a]provar / [n]egar`.
4. `/sair` (ou `/exit`, `/quit`) encerra a sessão. Ctrl+C também encerra a
   qualquer momento, inclusive no meio de uma rodada.

## Limitações conhecidas

- A aprovação de intercepts só é verificada enquanto uma rodada de chat está
  em andamento (não há checagem em segundo plano o tempo todo parado no
  prompt `>`), para não disputar a entrada padrão (stdin) com o prompt
  principal.
- Anexos de arquivo (upload) não são suportados por esta CLI; é só texto.
