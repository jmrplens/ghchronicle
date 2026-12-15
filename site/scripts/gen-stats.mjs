#!/usr/bin/env node
/**
 * Derives the landing page's numbers from the repository.
 *
 * Every figure on the landing is read from this file, never typed into the
 * page, so adding a collector or a sink updates the landing by itself. The
 * counts in the plain-Markdown docs had already drifted twice before this
 * existed: the README said thirty-two families when the source held
 * fifty-three measurements.
 *
 * A generator nothing runs is a copy with a script beside it, which is what
 * this was: no script entry, no Makefile target, no workflow, and six days of
 * drift on the landing page while the build and the lint both passed. --check
 * is the gate, and `pnpm run lint` runs it.
 *
 * Usage:
 *   node scripts/gen-stats.mjs           # write src/data/stats.json
 *   node scripts/gen-stats.mjs --check   # fail if it is stale
 */
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import process from "node:process";

const site = path.dirname(path.dirname(fileURLToPath(import.meta.url)));
const repo = path.dirname(site);

/** @param {string} dir @param {RegExp} re @returns {string[]} */
function matchesIn(dir, re) {
	const out = [];
	for (const file of fs.readdirSync(dir)) {
		if (!file.endsWith(".go") || file.endsWith("_test.go")) continue;
		const text = fs.readFileSync(path.join(dir, file), "utf8");
		for (const m of text.matchAll(re)) out.push(m[1]);
	}
	return out;
}

const measurements = new Set(
	matchesIn(path.join(repo, "internal/collect"), /Measurement:\s*"([a-z_]+)"/g),
);

const configSource = fs.readFileSync(
	path.join(repo, "internal/config/config.go"),
	"utf8",
);
const everyBlock = configSource.slice(
	configSource.indexOf("var defaultEvery"),
	configSource.indexOf("\n}", configSource.indexOf("var defaultEvery")),
);
const families = new Set(
	[...everyBlock.matchAll(/^\s+"([a-z]+)":/gm)].map((m) => m[1]),
);

// Groups are derived from the same table, for the same reason config.Groups()
// is: membership has one source, and a group exists because a family names it.
const groups = new Set(
	[...everyBlock.matchAll(/group:\s*"([a-z]+)"/g)].map((m) => m[1]),
);

// Counted from the configuration, not from the types: `stdout` in two formats
// is one output to a reader, and a type that implements Name() also counts the
// card accumulator, which is not a store at all.
const sinkStruct = configSource.slice(
	configSource.indexOf("type Sinks struct"),
	configSource.indexOf("\n}", configSource.indexOf("type Sinks struct")),
);
const sinks = new Set(
	[...sinkStruct.matchAll(/yaml:"([a-z_]+)"/g)]
		.map((m) => m[1])
		// Settings that live beside the sinks rather than being one: the format
		// stdout writes in, and where the ledger of already-written points is
		// kept. Counting them would claim outputs that do not exist.
		.filter(
			(key) =>
				!["stdout_format", "dedupe_file", "dedupe_horizon"].includes(key),
		),
);

// Panels, from a generated dashboard rather than from the specification, so
// the number is the one a user actually imports.
const dashboardDir = path.join(repo, "dashboards");
const dashboards = fs
	.readdirSync(dashboardDir)
	.filter((f) => f.startsWith("ghchronicle-") && f.endsWith(".json"));
/** @param {any[]} panels @returns {number} */
const countPanels = (panels) =>
	panels.reduce(
		(n, p) => n + (p.type === "row" ? countPanels(p.panels ?? []) : 1),
		0,
	);
const panels = countPanels(
	JSON.parse(fs.readFileSync(path.join(dashboardDir, dashboards[0]), "utf8"))
		.panels,
);

// The panels Prometheus has no answer for: a text panel in its dashboard where
// the InfluxDB one queries. The dashboards page states the count in its
// heading, and it said twenty-four, then twenty-five, while the files held
// twenty-eight and twenty-nine, since nothing read it.
/** @param {any[]} list @param {Map<string, string>} out @returns {Map<string, string>} */
const panelTypes = (list, out = new Map()) => {
	for (const p of list) {
		if (p.type === "row") panelTypes(p.panels ?? [], out);
		else out.set(p.title, p.type);
	}
	return out;
};
/** @param {string} name @returns {Map<string, string>} */
const typesOf = (name) =>
	panelTypes(
		JSON.parse(fs.readFileSync(path.join(dashboardDir, name), "utf8")).panels,
	);
const influxTypes = typesOf("ghchronicle-influxdb.json");
const promUnanswered = [...typesOf("ghchronicle-prometheus.json")].filter(
	([title, type]) => type === "text" && influxTypes.get(title) !== "text",
).length;

// The measurements a rename is looked for in, which the upgrading page states
// in prose: every one identity.json, the tag keys each measurement is written
// with, gives a full_name tag (migrate.Named).
const identity = JSON.parse(
	fs.readFileSync(path.join(repo, "internal/migrate/identity.json"), "utf8"),
);
const renamedIn = Object.values(identity).filter((tags) =>
	tags.includes("full_name"),
).length;

// And the account-wide measurements whose names of repositories -migrate asks
// GitHub about. The list is typed in renames.go and held there by a test to
// what the collectors write, so the page's count is read from the same list.
const renamesSource = fs.readFileSync(
	path.join(repo, "internal/migrate/renames.go"),
	"utf8",
);
const accountWideStart = renamesSource.indexOf("var accountWide = []string{");
if (accountWideStart < 0) {
	throw new Error("internal/migrate/renames.go no longer declares accountWide");
}
const accountWide = [
	...renamesSource
		.slice(accountWideStart, renamesSource.indexOf("\n}", accountWideStart))
		.matchAll(/"([a-z_]+)"/g),
].length;

const stats = {
	measurements: measurements.size,
	families: families.size,
	groups: groups.size,
	sinks: sinks.size,
	dashboards: dashboards.length,
	panels,
	promUnanswered,
	renamedIn,
	accountWide,
};
const out = path.join(site, "src/data/stats.json");
// Two spaces, which is what prettier asks of a JSON file here: a generator
// whose output the formatter then rejects is a gate that cannot be satisfied.
const latest = JSON.stringify(stats, null, 2) + "\n";

// The counts a reader meets in prose, which cannot be interpolated: a number
// spelled out in a sentence, and a frontmatter description, which is YAML and
// evaluates nothing. Those are the copies that drifted, so each one is named
// here with the pattern that captures its number, and --check holds the
// captured word against the count above. A page where the number is a numeral
// imports stats.json instead and is absent from this list.
//
// A count past ninety-nine is more than one word in English, so the patterns
// of a count that can reach it take spaces as well as hyphens.
//
// `NUMBER_WORDS` only needs the values currently in play. A count that moves
// to a word neither language has here fails with a line saying to add it,
// which is the point: nobody notices a number they were never asked about.
const NUMBER_WORDS = {
	en: {
		5: "five",
		10: "ten",
		11: "eleven",
		26: "twenty-six",
		27: "twenty-seven",
		28: "twenty-eight",
		29: "twenty-nine",
		34: "thirty-four",
		36: "thirty-six",
		37: "thirty-seven",
		95: "ninety-five",
		97: "ninety-seven",
		99: "ninety-nine",
		100: "one hundred",
		101: "one hundred and one",
		102: "one hundred and two",
		103: "one hundred and three",
		104: "one hundred and four",
		105: "one hundred and five",
		106: "one hundred and six",
		107: "one hundred and seven",
		108: "one hundred and eight",
		109: "one hundred and nine",
		110: "one hundred and ten",
		111: "one hundred and eleven",
		112: "one hundred and twelve",
		113: "one hundred and thirteen",
		114: "one hundred and fourteen",
		115: "one hundred and fifteen",
		116: "one hundred and sixteen",
		117: "one hundred and seventeen",
		118: "one hundred and eighteen",
		119: "one hundred and nineteen",
		154: "one hundred and fifty four",
		156: "one hundred and fifty six",
		162: "one hundred and sixty two",
		163: "one hundred and sixty three",
		164: "one hundred and sixty four",
		165: "one hundred and sixty five",
		166: "one hundred and sixty six",
		167: "one hundred and sixty seven",
		168: "one hundred and sixty eight",
		169: "one hundred and sixty nine",
		170: "one hundred and seventy",
		171: "one hundred and seventy one",
		172: "one hundred and seventy two",
		173: "one hundred and seventy three",
		174: "one hundred and seventy four",
		175: "one hundred and seventy five",
		176: "one hundred and seventy six",
		177: "one hundred and seventy seven",
		178: "one hundred and seventy eight",
		179: "one hundred and seventy nine",
	},
	es: {
		5: "cinco",
		10: "diez",
		11: "once",
		26: "veintiséis",
		27: "veintisiete",
		28: "veintiocho",
		29: "veintinueve",
		34: "treinta y cuatro",
		36: "treinta y seis",
		37: "treinta y siete",
		95: "noventa y cinco",
		97: "noventa y siete",
		99: "noventa y nueve",
		100: "cien",
		// Feminine, since the only counts past a hundred it spells are of medidas.
		101: "ciento una",
		102: "ciento dos",
		103: "ciento tres",
		104: "ciento cuatro",
		105: "ciento cinco",
		106: "ciento seis",
		107: "ciento siete",
		108: "ciento ocho",
		109: "ciento nueve",
		110: "ciento diez",
		111: "ciento once",
		112: "ciento doce",
		113: "ciento trece",
		114: "ciento catorce",
		115: "ciento quince",
		116: "ciento dieciséis",
		117: "ciento diecisiete",
		118: "ciento dieciocho",
		119: "ciento diecinueve",
		154: "ciento cincuenta y cuatro",
		156: "ciento cincuenta y seis",
		162: "ciento sesenta y dos",
		163: "ciento sesenta y tres",
		164: "ciento sesenta y cuatro",
		165: "ciento sesenta y cinco",
		166: "ciento sesenta y seis",
		167: "ciento sesenta y siete",
		168: "ciento sesenta y ocho",
		169: "ciento sesenta y nueve",
		170: "ciento setenta",
		171: "ciento setenta y uno",
		172: "ciento setenta y dos",
		173: "ciento setenta y tres",
		174: "ciento setenta y cuatro",
		175: "ciento setenta y cinco",
		176: "ciento setenta y seis",
		177: "ciento setenta y siete",
		178: "ciento setenta y ocho",
		179: "ciento setenta y nueve",
	},
};

const docs = "src/content/docs";
/** @type {{file: string, row?: string, locale: "en"|"es", key: keyof typeof stats, pattern: RegExp}[]} */
const CLAIMS = [
	{
		file: "../README.md",
		locale: "en",
		key: "measurements",
		pattern: /^([A-Za-z][A-Za-z -]*?) measurements across [a-z-]+ families/m,
	},
	{
		file: "../README.md",
		locale: "en",
		key: "families",
		pattern: /^[A-Za-z][A-Za-z -]*? measurements across ([a-z-]+) families/m,
	},
	{
		file: "../README.md",
		locale: "en",
		key: "sinks",
		pattern: /^([A-Za-z-]+) destinations, and more than one at a time/m,
	},
	{
		file: `${docs}/collectors/index.mdx`,
		locale: "en",
		key: "families",
		pattern: /^description: The ([a-z-]+) families of GitHub metrics/m,
	},
	{
		file: `${docs}/collectors/index.mdx`,
		locale: "en",
		key: "measurements",
		pattern: /^[A-Za-z-]+ families, ([a-z][a-z -]*?) measurements\./m,
	},
	{
		file: `${docs}/es/collectors/index.mdx`,
		locale: "es",
		key: "families",
		pattern: /^description: Las ([a-zá-ú ]+?) familias de métricas/m,
	},
	{
		file: `${docs}/es/collectors/index.mdx`,
		locale: "es",
		key: "measurements",
		pattern: /familias, ([a-zá-ú ]+?) medidas\./m,
	},
	{
		file: `${docs}/collectors/measurements.mdx`,
		locale: "en",
		key: "measurements",
		pattern: /^([A-Za-z][A-Za-z -]*?) measurements\. Each row/m,
	},
	{
		file: `${docs}/es/collectors/measurements.mdx`,
		locale: "es",
		key: "measurements",
		pattern: /^([A-Za-zá-ú ]+?) medidas\. Cada fila/m,
	},
	// The alphabetical index at the foot of the same page, and the README link
	// to it. All three said ninety-one while the index under them listed
	// ninety-two names, and nothing here looked at them.
	{
		file: `${docs}/collectors/measurements.mdx`,
		locale: "en",
		key: "measurements",
		pattern:
			/^([A-Za-z][A-Za-z -]*?), each link landing on the table it is in\./m,
	},
	{
		file: `${docs}/es/collectors/measurements.mdx`,
		locale: "es",
		key: "measurements",
		pattern: /^([A-Za-zá-ú ]+?), y cada enlace cae en la tabla/m,
	},
	{
		file: "../README.md",
		locale: "en",
		key: "measurements",
		pattern: /\[the (\d+) measurements\]\(/,
	},
	{
		file: `${docs}/sinks/index.mdx`,
		locale: "en",
		key: "sinks",
		pattern:
			/^description: "?Where to store GitHub metrics: ([a-z-]+) stores,/m,
	},
	{
		file: `${docs}/sinks/index.mdx`,
		locale: "en",
		key: "sinks",
		pattern: /^([A-Za-z-]+) sinks, and running more than one/m,
	},
	{
		file: `${docs}/es/sinks/index.mdx`,
		locale: "es",
		key: "sinks",
		pattern:
			/^description: "?Dónde guardar las métricas de GitHub: ([a-zá-ú]+) almacenes,/m,
	},
	{
		file: `${docs}/es/sinks/index.mdx`,
		locale: "es",
		key: "sinks",
		pattern: /^([A-Za-zá-ú]+) destinos, y usar más de uno/m,
	},
	{
		file: `${docs}/dashboards/panels.mdx`,
		locale: "en",
		key: "panels",
		pattern: /their ([a-z ]+?) panels, one capture each/,
	},
	{
		file: `${docs}/es/dashboards/panels.mdx`,
		locale: "es",
		key: "panels",
		pattern: /sus ([a-zá-ú ]+?) paneles, una captura/,
	},
	{
		file: `${docs}/dashboards/panels.mdx`,
		locale: "en",
		key: "panels",
		pattern: /Seventeen sections, ([a-z\n ]+?) panels, in the same places/,
	},
	{
		file: `${docs}/es/dashboards/panels.mdx`,
		locale: "es",
		key: "panels",
		pattern:
			/Diecisiete secciones, ([a-zá-ú\n ]+?) paneles, en los mismos sitios/,
	},
	{
		file: `${docs}/dashboards/panels.mdx`,
		locale: "en",
		key: "promUnanswered",
		pattern: /^## ([A-Za-z-]+) panels have no Prometheus answer at all$/m,
	},
	{
		file: `${docs}/es/dashboards/panels.mdx`,
		locale: "es",
		key: "promUnanswered",
		pattern: /^## ([A-Za-zá-ú-]+) paneles no tienen respuesta en Prometheus$/m,
	},
	{
		file: "../dashboards/README.md",
		locale: "en",
		key: "promUnanswered",
		pattern: /^([A-Za-z-]+) panels have no Prometheus answer at all,/m,
	},
	// One row per generated file, each holding its own count. Only the
	// InfluxDB row used to be checked, and the four below it said 152 while
	// all five files held 154.
	...dashboards.map((name) => ({
		file: "../dashboards/README.md",
		row: name,
		locale: "en",
		key: "panels",
		pattern: new RegExp(
			`^\\| \`${name.replaceAll(".", "\\.")}\` \\| (\\d+) \\|`,
			"m",
		),
	})),
];

/**
 * The claims that no longer state the count they are about.
 * @returns {string[]}
 */
function staleClaims() {
	const problems = [];
	for (const claim of CLAIMS) {
		const file = path.join(site, claim.file);
		const text = fs.readFileSync(file, "utf8");
		const found = text.match(claim.pattern);
		// A file holding several claims names the one that is stale.
		const shown =
			path.relative(repo, file) + (claim.row ? ` (the ${claim.row} row)` : "");
		if (!found) {
			problems.push(
				`${shown} no longer states the ${claim.key} count (looked for ${claim.pattern})`,
			);
			continue;
		}
		const want = String(stats[claim.key]);
		const word = NUMBER_WORDS[claim.locale][stats[claim.key]];
		if (!word) {
			problems.push(
				`NUMBER_WORDS.${claim.locale} has no word for ${want}: add it, then write it into ${shown}`,
			);
			continue;
		}
		// A sentence wraps, so the captured words can carry a newline.
		const got = found[1].toLowerCase().replaceAll(/\s+/g, " ").trim();
		if (got !== want && got !== word) {
			problems.push(
				`${shown} says "${found[1]}" where the repository holds ${want} ("${word}")`,
			);
		}
	}
	return problems;
}

if (process.argv.includes("--check")) {
	const committed = fs.existsSync(out) ? fs.readFileSync(out, "utf8") : "";
	if (committed !== latest) {
		const shown = committed.trim()
			? JSON.stringify(JSON.parse(committed))
			: "nothing";
		console.error(
			"[stats] src/data/stats.json is stale: the landing page advertises " +
				`${shown}, the repository holds ${JSON.stringify(stats)}.\n` +
				"  Refresh it with: pnpm run stats",
		);
		process.exit(1);
	}
	const problems = staleClaims();
	if (problems.length > 0) {
		console.error(
			"[stats] the counts written in prose no longer match the repository:",
		);
		for (const p of problems) console.error(`  ${p}`);
		process.exit(1);
	}
	console.log(
		"[stats] src/data/stats.json and every count written in prose match the repository.",
	);
} else {
	fs.writeFileSync(out, latest);
	console.log(
		`[stats] refreshed src/data/stats.json: ${JSON.stringify(stats)}`,
	);
}
