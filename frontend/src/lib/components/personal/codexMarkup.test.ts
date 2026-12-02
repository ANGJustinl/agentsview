import { describe, expect, it } from "vite-plus/test";
import { cleanCodexMarkup } from "./codexMarkup";

describe("cleanCodexMarkup", () => {
  it("turns a question reply into a quoted question and the answer", () => {
    const raw =
      '<send_user_message_question_reply>\n[{"questionItemId":"x","question":"能给我一个作品吗？","answer":"商业平台，已经上线"}]\n</send_user_message_question_reply>';
    expect(cleanCodexMarkup(raw)).toBe("> 能给我一个作品吗？\n\n商业平台，已经上线");
  });

  it("keeps the inner text when the reply is not JSON", () => {
    expect(
      cleanCodexMarkup("<send_user_message_question_reply>好的</send_user_message_question_reply>"),
    ).toBe("好的");
  });

  it("replaces a file citation with the file name", () => {
    const raw =
      '对照稿：\n:codex-file-citation{path="C:/Workplace/简历/优化对照稿.pdf" purpose="output"}\n结束';
    expect(cleanCodexMarkup(raw)).toBe("对照稿：\n`优化对照稿.pdf`\n结束");
  });

  it("handles Windows separators", () => {
    expect(cleanCodexMarkup(':codex-file-citation{path="C:\\a\\b.txt"}')).toBe("`b.txt`");
  });

  it("leaves placeholder citations and plain text alone", () => {
    expect(cleanCodexMarkup("示例 :codex-file-citation{...}")).toBe(
      "示例 :codex-file-citation{...}",
    );
    expect(cleanCodexMarkup("<section>正文</section>")).toBe("<section>正文</section>");
  });
});
