import { describe, expect, test } from "bun:test";
import { describeImportError } from "../src/pages/HealthPage/components/par2RepairReason";

describe("error of a failed import", () => {
	test("a repair without enough PAR2 data tells how much is missing", () => {
		const text = describeImportError(
			'PAR2 repair could not rebuild the missing articles: par2repair: unrepairable: needs 2050 recovery slices, set has 24, to rebuild "rel.part103.rar" and 1 more',
		);
		expect(text).toContain("2026 recovery blocks are missing (2050 needed, 24 available)");
		expect(text).toContain('Damaged: "rel.part103.rar" and 1 more.');
		expect(text).toContain("Replace the release");
		expect(text).not.toContain("par2repair");
	});

	test("other errors stay as they are", () => {
		const raw = 'RAR archive "a.part001.rar" is incomplete: only 102 of its 229 volumes can be read';
		expect(describeImportError(raw)).toBe(raw);
	});
});
