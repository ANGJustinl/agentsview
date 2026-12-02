import { describe, expect, it } from "vite-plus/test";
import type { DbMessage } from "../../api/generated/models/dbMessage.js";
import { QUESTION_TOOL, parseGoalParts, parseQuestionSet } from "./deskCards.js";

const questions = [
  {
    id: "layout",
    header: "布局",
    question: "问答卡片放在哪里？",
    options: [
      { label: "步骤里 (Recommended)", description: "跟随工具调用一起折叠" },
      { label: "步骤外", description: "始终单独显示" },
    ],
  },
  {
    id: "role_scope",
    header: "范围",
    question: "这个功能对谁开放？",
    options: [
      { label: "仅普通用户 (Recommended)", description: "管理员不受影响" },
      { label: "所有账号", description: "" },
    ],
  },
];

function message({
  content = "",
  events = [] as string[],
}: {
  content?: string;
  events?: string[];
}): DbMessage {
  return {
    ordinal: 0,
    role: "assistant",
    content: "",
    tool_calls: [
      {
        call_index: 0,
        category: "Other",
        tool_name: QUESTION_TOOL,
        input_json: JSON.stringify({ questions }),
        result_content: content,
        result_events: events.map((text) => ({ content: text })),
      },
    ],
  } as unknown as DbMessage;
}

describe("parseQuestionSet", () => {
  it("parses questions, recommended options, picks and custom answers", () => {
    const answers = {
      answers: {
        role_scope: { answers: ["仅普通用户"] },
        layout: { answers: ["放在侧边栏"] },
      },
    };
    const msg = message({ content: JSON.stringify(answers) });
    const set = parseQuestionSet(msg)!;
    expect(set.answered).toBe(true);
    const [layout, role] = set.questions;
    expect(layout).toMatchObject({
      id: "layout",
      header: "布局",
      answered: true,
      custom: ["放在侧边栏"],
    });
    expect(layout!.options.every((option) => !option.picked)).toBe(true);
    expect(role!.options[0]).toMatchObject({
      label: "仅普通用户",
      recommended: true,
      picked: true,
    });
    expect(role!.options[1]).toMatchObject({
      label: "所有账号",
      recommended: false,
      picked: false,
    });
    expect(role!.custom).toEqual([]);
  });

  it("reads the answer from a result event when the call result is empty", () => {
    const set = parseQuestionSet(
      message({ events: [JSON.stringify({ answers: { role_scope: { answers: ["所有账号"] } } })] }),
    )!;
    expect(set.questions[1]!.options[1]!.picked).toBe(true);
    expect(set.questions[0]!.answered).toBe(false);
  });

  it("reports an empty answer as unanswered", () => {
    const set = parseQuestionSet(message({ content: '{"answers":{}}' }))!;
    expect(set.answered).toBe(false);
    expect(set.questions.every((q) => !q.answered)).toBe(true);
  });

  it("ignores other tools", () => {
    const other = {
      ...message({}),
      tool_calls: [{ call_index: 0, category: "Bash", tool_name: "shell" }],
    } as unknown as DbMessage;
    expect(parseQuestionSet(other)).toBeNull();
  });
});

describe("parseGoalParts", () => {
  const block =
    '<codex_internal_context source="user_goal">\nUser set the goal: "这是官方给的demo图纸. 不是最终阶段"\nUser set goal status: "active".\n</codex_internal_context>';

  it("extracts the goal and status", () => {
    expect(parseGoalParts(block)).toEqual([
      { kind: "goal", value: { goal: "这是官方给的demo图纸. 不是最终阶段", status: "active" } },
    ]);
  });

  it("keeps the other text in the message", () => {
    expect(parseGoalParts(block + "\n\n继续做下一步")?.at(-1)).toEqual({
      kind: "text",
      value: "继续做下一步",
    });
  });

  it("keeps raw and escaped status transitions in order with surrounding prose", () => {
    const paused =
      '<codex_internal_context source="user_goal">\nUser set goal status: "paused".\n</codex_internal_context>';
    const active =
      '\\<codex_internal_context source="user_goal">\\\r\nUser set goal status: "active".\\\r\n\\</codex_internal_context>';
    expect(parseGoalParts("Before\n" + paused + "\n\\\n" + active + "After")).toEqual([
      { kind: "text", value: "Before" },
      { kind: "goal", value: { goal: "", status: "paused" } },
      { kind: "goal", value: { goal: "", status: "active" } },
      { kind: "text", value: "After" },
    ]);
    expect(parseGoalParts("~~~xml\n" + paused + "\n~~~")).toBeNull();
  });

  it("leaves goal continuation prompts and plain text alone", () => {
    expect(
      parseGoalParts('<codex_internal_context source="goal">keep going</codex_internal_context>'),
    ).toBeNull();
    expect(parseGoalParts("hello")).toBeNull();
  });
});
