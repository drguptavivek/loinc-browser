import type { SearchParams } from './api';
import { OBS_TYPES, LAB_SUBTYPES, type Facet } from './obstypes';
import { SPECIALTIES } from './specialties';

// Find-mode filters on three axes: observation type (with a lab sub-type), specialty, and panels.
// The class lists are generated from the LOINC release (scripts/gen-find-filters.py); the class
// filter is an exact match and repeatable, so each axis is a list of classes and two axes intersect.
export type Domain = { id: string; label: string; hint: string; params: SearchParams };

const EVERYTHING: Domain = { id: 'all', label: 'Everything', hint: 'search all LOINC terms', params: {} };

export const DOMAINS: Domain[] = [
	...OBS_TYPES.map((t) => ({ id: t.id, label: t.label, hint: t.hint ?? '', params: { class: t.classes } })),
	EVERYTHING
];

export function domainById(id: string | null | undefined): Domain {
	return DOMAINS.find((d) => d.id === id) ?? DOMAINS.find((d) => d.id === 'lab')!;
}

export { LAB_SUBTYPES, SPECIALTIES };

export type PanelsAxis = '' | 'only' | 'exclude';
export const PANEL_OPTIONS: { id: PanelsAxis; label: string }[] = [
	{ id: '', label: 'Items & panels' },
	{ id: 'only', label: 'Panels only' },
	{ id: 'exclude', label: 'Single items only' }
];

export type FindFilters = { type: string; lab: string; specialty: string; panels: PanelsAxis };

const byId = (list: Facet[], id: string) => list.find((f) => f.id === id);

// Classes common to every chosen axis; an empty intersection becomes a class no term has, so
// the search honestly returns nothing instead of silently dropping a filter.
function intersect(lists: string[][]): string[] | undefined {
	if (!lists.length) return undefined;
	const out = lists.reduce((a, b) => a.filter((c) => b.includes(c)));
	return out.length ? out : ['(no class in both)'];
}

export function filterParams(f: FindFilters): SearchParams {
	const type = f.type === 'lab' && f.lab ? byId(LAB_SUBTYPES, f.lab) : byId(OBS_TYPES, f.type);
	const lists = [type?.classes, byId(SPECIALTIES, f.specialty)?.classes].filter((l): l is string[] => !!l);
	return { class: intersect(lists), ...(f.panels ? { panels: f.panels } : {}) };
}

// URL form: obs=lab&lab=haematology&specialty=eye&panels=only; lab is the default type.
// Old links used domain= with the former chip ids; those that still exist map onto type.
export function filtersFromURL(p: URLSearchParams): FindFilters {
	const type = p.get('obs') ?? p.get('domain') ?? 'lab';
	const panels = p.get('panels');
	return {
		type: DOMAINS.some((d) => d.id === type) ? type : 'lab',
		lab: p.get('lab') ?? '',
		specialty: p.get('specialty') ?? '',
		panels: panels === 'only' || panels === 'exclude' ? panels : ''
	};
}

export function filtersToURL(f: FindFilters, p: URLSearchParams) {
	if (f.type !== 'lab') p.set('obs', f.type);
	if (f.type === 'lab' && f.lab) p.set('lab', f.lab);
	if (f.specialty) p.set('specialty', f.specialty);
	if (f.panels) p.set('panels', f.panels);
}
