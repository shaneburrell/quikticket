<script lang="ts">
	import Chart from 'chart.js/auto';
	import type { ChartConfiguration } from 'chart.js';

	interface Props {
		config: ChartConfiguration;
		class?: string;
		label?: string;
	}
	let { config, class: cls = 'h-64', label }: Props = $props();

	let canvas: HTMLCanvasElement | undefined = $state();
	let chart: Chart | undefined;
	let isDark = $state(false);

	$effect(() => {
		if (typeof document === 'undefined') return;
		const root = document.documentElement;
		const syncTheme = () => {
			isDark = root.getAttribute('data-theme') === 'qt-dark';
		};
		syncTheme();
		const mo = new MutationObserver(syncTheme);
		mo.observe(root, { attributes: true, attributeFilter: ['data-theme'] });
		return () => mo.disconnect();
	});

	// Rebuild (not mutate) on config or theme change: the datasets swap shape
	// between windows and Chart.js merge semantics are more surprising than a rebuild.
	$effect(() => {
		if (!canvas) return;
		const textColor = isDark ? '#cbd5e1' : '#334155';
		const gridColor = isDark ? 'rgba(148, 163, 184, 0.16)' : 'rgba(100, 116, 139, 0.16)';
		const borderColor = isDark ? 'rgba(148, 163, 184, 0.28)' : 'rgba(100, 116, 139, 0.28)';

		const baseScales = (config.options?.scales ?? {}) as Record<string, Record<string, unknown>>;
		const themedScales: Record<string, unknown> = {};
		const scaleKeys = Object.keys(baseScales).length > 0 ? Object.keys(baseScales) : ['x', 'y'];
		for (const key of scaleKeys) {
			const s = baseScales[key] ?? {};
			const ticks = (s.ticks as Record<string, unknown> | undefined) ?? {};
			const grid = (s.grid as Record<string, unknown> | undefined) ?? {};
			const border = (s.border as Record<string, unknown> | undefined) ?? {};
			themedScales[key] = {
				...s,
				ticks: { color: textColor, ...ticks },
				grid: { color: gridColor, ...grid },
				border: { color: borderColor, ...border }
			};
		}

		const basePlugins = (config.options?.plugins ?? {}) as Record<string, unknown>;
		const baseLegend = (basePlugins.legend as Record<string, unknown> | undefined) ?? {};
		const baseLegendLabels = (baseLegend.labels as Record<string, unknown> | undefined) ?? {};

		const themedConfig: ChartConfiguration = {
			...config,
			options: {
				...config.options,
				color: textColor,
				scales: themedScales as ChartConfiguration['options'] extends { scales?: infer S } ? S : never,
				plugins: {
					...basePlugins,
					legend: {
						...baseLegend,
						labels: {
							color: textColor,
							...baseLegendLabels
						}
					}
				}
			}
		};

		chart?.destroy();
		chart = new Chart(canvas, themedConfig);
		return () => chart?.destroy();
	});
</script>

<div class="relative w-full {cls}" role="img" aria-label={label ?? 'chart'}>
	<canvas bind:this={canvas}></canvas>
</div>
