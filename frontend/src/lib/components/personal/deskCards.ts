// Structured views for two Codex markers that otherwise show up as raw JSON or tags:
// the request_user_input tool call (questions + the user's picks) and the
// <codex_internal_context source="user_goal"> block the app writes when a goal is set.
import type { DbMessage } from "../../api/generated/models/dbMessage.js";
import type { DbToolCall } from "../../api/generated/models/dbToolCall.js";

export const QUESTION_TOOL = "request_user_input";
const RECOMMENDED = /\s*\(Recommended\)\s*$/i;

export type QuestionOption = {
  label: string;
  description: string;
  recommended: boolean;
  picked: boolean;
};
export type Question = {
  id: string;
  header: string;
  question: string;
  options: QuestionOption[];
  custom: string[];
  answered: boolean;
};
export type QuestionSet = { questions: Question[]; answered: boolean };

function questionCall(message: DbMessage): DbToolCall | undefined {
  return message.tool_calls?.find((call) => call.tool_name === QUESTION_TOOL);
}

function parseJson(text: string | undefined): unknown {
  if (!text) return undefined;
  try {
    return JSON.parse(text);
  } catch {
    return undefined;
  }
}

const str = (value: unknown) => (typeof value === "string" ? value.trim() : "");
const record = (value: unknown): Record<string, unknown> =>
  value && typeof value === "object" && !Array.isArray(value)
    ? (value as Record<string, unknown>)
    : {};

// The answer arrives as the tool result; async calls store it as a result event instead.
function answerText(call: DbToolCall): string | undefined {
  const events = call.result_events ?? [];
  for (let i = events.length - 1; i >= 0; i--) {
    const content = events[i]?.content;
    if (content && content.includes('"answers"')) return content;
  }
  return call.result_content || undefined;
}

export function parseQuestionSet(message: DbMessage): QuestionSet | null {
  const call = questionCall(message);
  if (!call) return null;
  const input = record(parseJson(call.input_json));
  const list = Array.isArray(input.questions) ? input.questions : [];
  if (!list.length) return null;
  const answers = record(record(parseJson(answerText(call))).answers);
  const questions = list.map((raw, index): Question => {
    const item = record(raw);
    const id = str(item.id) || String(index);
    const submitted = record(answers[id]).answers;
    const picks = Array.isArray(submitted) ? submitted.map(str).filter(Boolean) : [];
    const options = (Array.isArray(item.options) ? item.options : []).map(
      (option): QuestionOption => {
        const entry = record(option);
        const raw = str(entry.label);
        const label = raw.replace(RECOMMENDED, "");
        return {
          label,
          description: str(entry.description),
          recommended: RECOMMENDED.test(raw),
          picked: picks.some((pick) => pick.replace(RECOMMENDED, "") === label),
        };
      },
    );
    const known = new Set(options.map((option) => option.label));
    return {
      id,
      header: str(item.header),
      question: str(item.question),
      options,
      custom: picks.filter((pick) => !known.has(pick.replace(RECOMMENDED, ""))),
      answered: picks.length > 0,
    };
  });
  return { questions, answered: questions.some((q) => q.answered) };
}

export type Goal = { goal: string; status: string };
export type GoalPart = { kind: "goal"; value: Goal } | { kind: "text"; value: string };

// Only recognize a control record on its own line, outside a Markdown fence.
// Desktop exports can backslash-escape the tags and the line breaks.
const GOAL_OR_FENCE =
  /^ {0,3}(?:(`{3,}|~{3,})([^\r\n]*)|(\\?)<codex_internal_context[ \t]+source=["']user_goal["'][ \t]*\\?>\\?)/gm;
const GOAL_END = /\\?<\/codex_internal_context\\?>\\?/g;
const SET_GOAL =
  /^User set the goal:\s*"([\s\S]+?)"\.?(?:\s+User set goal status:\s*"([^"\r\n]+)"\.?)?$/;
const SET_STATUS = /^User set goal status:\s*"([^"\r\n]+)"\.?$/;

export function parseGoalParts(content: string): GoalPart[] | null {
  if (!content?.includes("user_goal")) return null;
  const markers = new RegExp(GOAL_OR_FENCE);
  const end = new RegExp(GOAL_END);
  const parts: GoalPart[] = [];
  let last = 0;
  let fence = "";
  function addText(raw: string) {
    // A lone backslash line is an escaped blank line between control records.
    const value = raw.replace(/^(?:[ \t]*\\?[ \t]*\r?\n)+|(?:\r?\n[ \t]*\\?[ \t]*)+$/g, "");
    if (value.trim()) parts.push({ kind: "text", value });
  }
  for (let match; (match = markers.exec(content));) {
    const delimiter = match[1];
    if (delimiter) {
      if (!fence) fence = delimiter;
      else if (delimiter.startsWith(fence) && !match[2]?.trim()) fence = "";
      continue;
    }
    if (fence) continue;
    end.lastIndex = markers.lastIndex;
    const close = end.exec(content);
    if (!close) continue;
    let body = content.slice(markers.lastIndex, close.index).trim();
    if (match[3]) body = body.replace(/\\(?=\r?$)/gm, "").trim();
    const set = SET_GOAL.exec(body);
    const status = set?.[2] ?? SET_STATUS.exec(body)?.[1] ?? "";
    if (!set && !status) continue;
    addText(content.slice(last, match.index));
    parts.push({ kind: "goal", value: { goal: set?.[1]?.trim() ?? "", status } });
    last = markers.lastIndex = end.lastIndex;
  }
  if (!parts.length) return null;
  addText(content.slice(last));
  return parts;
}
