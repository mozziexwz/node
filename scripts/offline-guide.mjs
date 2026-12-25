// Print the offline guide, or compare it with a desktop repository's copy.
import fs from "node:fs";
import assert from "node:assert/strict";

const [name, file] = process.argv.slice(2);
assert.ok(["launcher", "local"].includes(name), "Usage: node scripts/offline-guide.mjs launcher|local [offline.html]");
const read = path => fs.readFileSync(path, "utf8").replaceAll("\r\n", "\n");
const dir = new URL("../apps/web/public/guides/", import.meta.url);
const html = read(new URL(name + ".html", dir));
const script = read(new URL("guide.js", dir)).trimEnd();
const tag = '<script src="guide.js"></script>';
assert.equal(html.split(tag).length, 2, "Expected exactly one shared guide script");
const offline = html.replace(tag, () => `<script>\n${script}\n</script>`);
if (file) {
  assert.ok(read(file) === offline, `${file} is out of sync with ${name}.html or guide.js`);
} else {
  process.stdout.write(offline);
}
