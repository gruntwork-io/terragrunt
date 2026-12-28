import { getCollection, getEntry, type CollectionEntry } from 'astro:content';
import { isCompleted } from '@lib/experiments';
import { getLatestVersion, isPublished } from '@lib/release';

type CommandEntry = CollectionEntry<'commands'>;

type CommandExperiment = NonNullable<CommandEntry['data']['experiment']>;

/**
 * Returns the commands whose `since` release has shipped, or every command in
 * dev.
 */
export async function getPublishedCommands(): Promise<CommandEntry[]> {
	const commands = await getCollection('commands');
	const visible = await Promise.all(commands.map((command) => isPublished(command.data.since)));
	return commands.filter((_, i) => visible[i]);
}

/**
 * Returns the experiment that gates the command while that experiment is
 * active, and `undefined` once the release that completes it has shipped or
 * when no experiment gates the command.
 */
export async function activeExperiment(command: CommandEntry): Promise<CommandExperiment | undefined> {
	const { name, experiment } = command.data;
	if (experiment === undefined) return undefined;

	const found = await getEntry('experiments', experiment.control);
	if (!found) throw new Error(`command "${name}" names experiment "${experiment.control}", which doesn't exist`);
	return isCompleted(found, await getLatestVersion()) ? undefined : experiment;
}
