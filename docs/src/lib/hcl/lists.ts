import validationExcludedFunctions from '../../data/hcl/validation-excluded-functions.json';

const lists: Record<string, string[]> = {
	'validation-excluded-functions': validationExcludedFunctions.map(openTofuFunctionLink),
};

const placeholder = /^\{\{list:([a-z0-9-]+)\}\}$/gm;

// Reports whether every {{list:<name>}} line of markdown names a list in `lists`.
export function knownLists(markdown: string): boolean {
	return [...markdown.matchAll(placeholder)].every(([, name]) => Object.hasOwn(lists, name));
}

// Replaces each line of markdown that holds only {{list:<name>}} with a bullet per item of that list.
export function expandLists(markdown: string): string {
	return markdown.replace(placeholder, (_, name: string) => lists[name].map((item) => `- ${item}`).join('\n'));
}

function openTofuFunctionLink(name: string): string {
	return `[\`${name}()\`](https://opentofu.org/docs/language/functions/${name}/)`;
}
