---
name: supabase-rls-audit
version: 1.0.0
description: Detecta exposição de dados em projetos Supabase causada por RLS ausente,
  desligada ou permissiva, e por chave privilegiada exposta no cliente.
when_to_use: Alvo serve HTTP, responde em *.supabase.co, ou o bundle JS contém
  sb_publishable_ / sb_secret_ / JWT com claim "role".
deps: [http, json, jq]
---

# Supabase RLS Audit

## Modelo mental

Supabase é Postgres + PostgREST + Auth + Storage. A chave pública (`anon` ou
`sb_publishable_...`) vai no front por design — ela não protege nada. Quem
protege é a **Row Level Security** de cada tabela.

Três estados possíveis por tabela:

- RLS **off** → a chave pública lê e escreve tudo. Crítico.
- RLS **on + policy permissiva** (`using (true)`) → lê tudo. Crítico.
- RLS **on + policy correta** → devolve só o que é do usuário. OK.

Chave `service_role` / `sb_secret_...` no bundle = bypass total de RLS.

## Fase 1 — descoberta

1. Procurar no HTML e nos chunks JS: `*.supabase.co`, `sb_publishable_`,
   `sb_secret_`, `eyJhbGciOi` (JWT), `supabase.createClient`.
2. Extrair `<ref>` da URL. Chave considerada pública se for `sb_publishable_`
   ou JWT com `"role":"anon"`.
3. Ler `/auth/v1/settings` → mostra provedores e se `disable_signup` é false.

## Fase 2 — enumeração do schema

```
GET /rest/v1/            headers: apikey, Authorization: Bearer <chave>
```

PostgREST devolve o spec OpenAPI com **todas as tabelas e colunas**. Sem isso,
não prossiga: é a base do teste.

## Fase 3 — matriz de teste

| Ação | Request | Indica falha |
|---|---|---|
| Ler tabela | `GET /rest/v1/<t>?select=*&limit=1` | 200 com linhas |
| Contar sem baixar | `HEAD /rest/v1/<t>` + `Prefer: count=exact` | `Content-Range` > 0 |
| Escrever | `POST /rest/v1/<t>` + `Prefer: return=representation` | 201 com o objeto |
| Alterar | `PATCH /rest/v1/<t>?id=eq.<x>` + `Prefer: return=representation` | 200 com objeto |
| Apagar | `DELETE /rest/v1/<t>?id=eq.<x>` | 204 |
| RPC exposta | `POST /rest/v1/rpc/<fn>` `{}` | 200, e atenção a SECURITY DEFINER |
| Storage listado | `POST /storage/v1/object/list/<bucket>` `{"prefix":"","limit":3}` | lista de arquivos |
| Storage público | `GET /storage/v1/object/public/<bucket>/<path>` | 200 no binário |
| Signup aberto | `POST /auth/v1/signup` | 200 com session |

Outros schemas: header `Accept-Profile` / `Content-Profile`.

## Fase 4 — anti-falso-positivo (obrigatório)

1. `200 + []` **não é achado**. Pode ser RLS correta ou tabela vazia. Confirme
   com uma segunda tabela e com `HEAD` + `count=exact`.
2. Distinga erro: `42501` = RLS bloqueou. `42P01` = tabela não existe.
   `401` = falta header `apikey`.
3. Confirme que a chave é `anon`/`publishable`. Se for `service_role`, o achado
   muda de "RLS quebrada" para "chave privilegiada exposta".
4. Descarte o que é público por design: catálogo, blog, post, país, categoria.
5. Confirme que o projeto pertence ao alvo (compare com o domínio), não é demo.

## Fase 5 — severidade

- **Crítica** — `service_role` exposta, ou tabela com PII/credencial legível
- **Alta** — leitura de tabela de usuário, pedido, pagamento, sessão
- **Média** — escrita/update liberado, Storage listável
- **Baixa** — tabela pública de catálogo, signup aberto
- **Informativa** — schema exposto sem dado sensível

## Fase 6 — evidência

Request cru, status, `Content-Range`, 1 a 3 linhas de amostra com PII
mascarada, e o trecho do OpenAPI que mostra a tabela. Sem isso o achado não
sobe.

## Não fazer

- `select=*` sem `limit` em tabela grande
- `DELETE` em produção sem checar o registro antes
- Rajada de `POST` (rate limit do Supabase é por projeto)
- Reportar RLS de tabela sem dado
