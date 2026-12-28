import { describe, expect, test } from 'bun:test';
import { expandLists, knownLists } from './lists';

describe('expandLists', () => {
	test('replaces a placeholder line with a bullet per item', () => {
		const expanded = expandLists('Except these:\n\n{{list:validation-excluded-functions}}\n\nNothing else.');
		expect(expanded).toStartWith(
			'Except these:\n\n' +
				'- [`abspath()`](https://opentofu.org/docs/language/functions/abspath/)\n' +
				'- [`file()`](https://opentofu.org/docs/language/functions/file/)\n',
		);
		expect(expanded).toEndWith(
			'- [`templatefile()`](https://opentofu.org/docs/language/functions/templatefile/)\n\nNothing else.',
		);
	});

	test('leaves a placeholder inside a line alone', () => {
		const markdown = 'See {{list:validation-excluded-functions}} here.';
		expect(expandLists(markdown)).toBe(markdown);
	});
});

describe('knownLists', () => {
	test('accepts markdown without placeholders', () => {
		expect(knownLists('No lists.')).toBe(true);
	});

	test('rejects a placeholder that names no list', () => {
		expect(knownLists('{{list:no-such-list}}')).toBe(false);
	});
});
