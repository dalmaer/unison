import test from "node:test";
import assert from "node:assert/strict";
import { EMOJI_GROUPS, searchEmoji } from "./ui/emoji.js";

test("EMOJI_GROUPS starts with store defaultEmojis and has no duplicates", () => {
  assert.equal(EMOJI_GROUPS[0].title, "Unison mascots");
  assert.deepEqual(
    EMOJI_GROUPS[0].emoji.map((item) => item.emoji),
    ["🦊", "🐙", "🦉", "🐝", "🐢", "🦄", "🐧", "🦖", "🐬", "🦜", "🐳", "🦔"],
  );

  const seen = new Set();
  for (const group of EMOJI_GROUPS) {
    assert.ok(group.emoji.length > 0, `empty group: ${group.title}`);
    for (const item of group.emoji) {
      assert.equal(seen.has(item.emoji), false, `duplicate emoji: ${item.emoji}`);
      seen.add(item.emoji);
      assert.ok(item.label.length > 0, `missing label for ${item.emoji}`);
    }
  }
  assert.ok(seen.size >= 150, `expected expanded palette, got ${seen.size}`);
});

test("searchEmoji finds pirate flag and filters by multi-word keywords", () => {
  assert.equal(searchEmoji(""), EMOJI_GROUPS);
  assert.equal(searchEmoji("   "), EMOJI_GROUPS);

  const byWord = searchEmoji("pirate").flatMap((g) => g.emoji.map((i) => i.emoji));
  assert.ok(byWord.includes("🏴‍☠️"), `expected pirate flag in ${JSON.stringify(byWord)}`);

  const byFlag = searchEmoji("pirate flag").flatMap((g) => g.emoji.map((i) => i.emoji));
  assert.deepEqual(byFlag, ["🏴‍☠️"]);

  const byGlyph = searchEmoji("🏴‍☠️").flatMap((g) => g.emoji.map((i) => i.emoji));
  assert.deepEqual(byGlyph, ["🏴‍☠️"]);

  assert.deepEqual(searchEmoji("nonexistent-xyz-token"), []);
});
