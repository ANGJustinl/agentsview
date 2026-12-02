// Codex writes a few app-only markers into message text. The desktop app renders
// them as widgets; here they would show up as raw tags, so turn them into Markdown.

const QUESTION_REPLY =
  /<send_user_message_question_reply>\s*([\s\S]*?)\s*<\/send_user_message_question_reply>/g;
// Only real citations carry path="..."; examples like ":codex-file-citation{...}" stay as written.
const FILE_CITATION = /:codex-file-citation\{([^{}\n]*\bpath="[^"\n]+"[^{}\n]*)\}/g;

type QuestionReply = { question?: unknown; answer?: unknown };

function quote(text: string): string {
  return text
    .split("\n")
    .map((line) => `> ${line}`)
    .join("\n");
}

function questionReply(_: string, body: string): string {
  try {
    const items: unknown = JSON.parse(body);
    const list = (Array.isArray(items) ? items : [items]) as QuestionReply[];
    const parts = list
      .filter((item) => item && typeof item === "object")
      .map((item) => {
        const question = typeof item.question === "string" ? item.question.trim() : "";
        const answer = typeof item.answer === "string" ? item.answer.trim() : "";
        return [question && quote(question), answer].filter(Boolean).join("\n\n");
      })
      .filter(Boolean);
    if (parts.length) return parts.join("\n\n");
  } catch {
    // Not JSON: fall through and show the inner text.
  }
  return body;
}

function fileCitation(_: string, attrs: string): string {
  const path = /\bpath="([^"]+)"/.exec(attrs)?.[1] ?? "";
  const name = path.split(/[\\/]/).filter(Boolean).pop() ?? path;
  return `\`${name}\``;
}

export function cleanCodexMarkup(text: string): string {
  if (
    !text ||
    (!text.includes("<send_user_message_question_reply>") &&
      !text.includes(":codex-file-citation{"))
  )
    return text;
  return text.replace(QUESTION_REPLY, questionReply).replace(FILE_CITATION, fileCitation);
}
