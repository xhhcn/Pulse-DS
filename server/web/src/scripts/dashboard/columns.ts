/** The columns the view menu can hide (the name always stays), in the table's order. */
export const OPTIONAL_COLS = ['loc', 'os', 'health', 'cpu', 'mem', 'disk', 'net', 'uptime'] as const;
export type OptionalCol = (typeof OPTIONAL_COLS)[number];
