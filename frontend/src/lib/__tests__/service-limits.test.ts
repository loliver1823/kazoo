import { describe, expect, it } from "vitest";
import { backend } from "../../../wailsjs/go/models";
import { arcodText, clockTime, zarzText } from "@/lib/service-limits";

const now = Math.floor(new Date(2026, 11, 31, 4, 10).getTime() / 1000);
const at = (minutes: number) => now + minutes * 60;
const limits = (over: Partial<backend.ServiceLimits>) => new backend.ServiceLimits({
    hour_used: 0, hour_limit: 120, day_used: 0, day_limit: 0, frees_at: 0, blocked_to: 0, arcod_down: false,
    pass_until: 0, refused_until: 0, pass_refused: false, ...over,
});

describe("service limits", () => {
    it("says how much of the hourly allowance is used", () => {
        expect(arcodText(limits({}), now)).toBe("0 of 120 songs used this hour");
        expect(arcodText(limits({ hour_used: 34, frees_at: at(20) }), now)).toBe(`34 of 120 songs used this hour, first one frees up at ${clockTime(at(20), now)}`);
        expect(arcodText(limits({ hour_used: 120, frees_at: at(20) }), now)).toContain("more from");
        expect(arcodText(limits({ hour_used: 34, blocked_to: at(15) }), now)).toBe(`limit reached, tries again at ${clockTime(at(15), now)} (in 15m)`);
    });

    it("says when arcod is left alone because it does not deliver", () => {
        expect(arcodText(limits({ arcod_down: true, blocked_to: at(15) }), now)).toContain("not delivering songs right now, tries again at");
    });

    it("says how long Zarz's pass or refusal lasts", () => {
        expect(zarzText(limits({}), now)).toContain("needs a check");
        expect(zarzText(limits({ pass_until: at(90) }), now)).toBe(`check done, good until ${clockTime(at(90), now)} (in 1h 30m)`);
        expect(zarzText(limits({ refused_until: at(26) }), now)).toBe(`too many tries, no checks until ${clockTime(at(26), now)} (in 26m)`);
        expect(zarzText(limits({ refused_until: at(26), pass_refused: true }), now)).toContain("took your check");
    });

    it("names the day when it is not today", () => {
        expect(clockTime(at(24 * 60), now)).not.toBe(clockTime(at(0), now));
    });
});
