import { useId, type CSSProperties, type ReactNode } from "react"
import { cn } from "@/lib/utils"
import { kindAccent, type ArtifactKind } from "./kinds"

/*
 * One drawing per kind, in the kind's registry colour and the theme's own
 * tokens: an app window, a chart, a page with a cursor, a workbook. It says
 * what an item is before its name is read. It is drawn from code, so nothing
 * of the artifact is fetched or shown.
 */

function drawing(kind: ArtifactKind, id: string): ReactNode {
  switch (kind) {
    case "docs": return <>
      <rect x="82" y="28" width="156" height="190" rx="8" fill="var(--card)" stroke="var(--kind)" strokeOpacity=".55" strokeWidth="2"/>
      <rect x="102" y="50" width="84" height="11" rx="5" fill="var(--kind)"/>
      <rect x="102" y="74" width="116" height="6" rx="3" fill="var(--foreground)" opacity="0.16"/>
      <rect x="102" y="87" width="98" height="6" rx="3" fill="var(--foreground)" opacity="0.16"/>
      <rect x="102" y="104" width="116" height="44" rx="6" fill="var(--kind)" opacity="0.16"/>
      <rect x="112" y="126" width="12" height="14" rx="2" fill="var(--kind)" opacity="0.7"/>
      <rect x="129" y="118" width="12" height="22" rx="2" fill="var(--kind)" opacity="0.7"/>
      <rect x="146" y="112" width="12" height="28" rx="2" fill="var(--kind)"/>
      <rect x="168" y="118" width="40" height="6" rx="3" fill="var(--foreground)" opacity="0.16"/>
      <rect x="168" y="130" width="28" height="6" rx="3" fill="var(--foreground)" opacity="0.16"/>
      <rect x="102" y="162" width="108" height="6" rx="3" fill="var(--foreground)" opacity="0.16"/>
      <rect x="102" y="175" width="72" height="6" rx="3" fill="var(--foreground)" opacity="0.16"/>
      <g><path d="M180 154v20" stroke="var(--rose)" strokeWidth="3"/>
      <rect x="178.5" y="141" width="40" height="13" rx="3" fill="var(--rose)"/></g>
      <g><path d="M222 66v20" stroke="var(--azure)" strokeWidth="3"/>
      <rect x="220.5" y="53" width="47" height="13" rx="3" fill="var(--azure)"/></g>
    </>
    case "slides": return <>
      <rect x="98" y="30" width="164" height="98" rx="8" fill="var(--kind)" opacity="0.2"/>
      <rect x="80" y="46" width="176" height="108" rx="8" fill="var(--kind)" opacity="0.38"/>
      <rect x="58" y="64" width="190" height="114" rx="9" fill="var(--card)"/>
      <rect x="58" y="64" width="190" height="114" rx="9" fill="var(--kind)" fillOpacity=".9"/>
      <rect x="76" y="84" width="88" height="12" rx="6" fill="#fff" opacity="0.95"/>
      <rect x="76" y="104" width="58" height="8" rx="4" fill="#fff" opacity="0.6"/>
      <path d="M206 128a27 27 0 1 1-27-27v27Z" fill="#fff" opacity=".55"/>
      <path d="M185 95a27 27 0 0 1 27 27h-27Z" fill="#fff"/>
      <rect x="76" y="152" width="34" height="10" rx="5" fill="#fff" opacity="0.9"/>
    </>
    case "design": return <>
      <rect x="48" y="44" width="104" height="132" rx="6" fill="var(--card)" stroke="var(--kind)" strokeOpacity=".55" strokeWidth="2"/>
      <rect x="48" y="44" width="104" height="60" rx="6" fill="var(--kind)" opacity="0.35"/>
      <rect x="62" y="118" width="60" height="8" rx="4" fill="var(--foreground)" opacity="0.5"/>
      <rect x="62" y="134" width="74" height="6" rx="3" fill="var(--foreground)" opacity="0.16"/>
      <rect x="62" y="150" width="34" height="13" rx="6.5" fill="var(--kind)"/>
      <rect x="176" y="30" width="62" height="112" rx="8" fill="var(--card)" stroke="var(--kind)" strokeOpacity=".55" strokeWidth="2"/>
      <rect x="176" y="30" width="62" height="44" rx="8" fill="var(--kind)" opacity="0.35"/>
      <rect x="186" y="86" width="36" height="6" rx="3" fill="var(--foreground)" opacity="0.5"/>
      <rect x="186" y="99" width="42" height="6" rx="3" fill="var(--foreground)" opacity="0.16"/>
      <path d="M150 186C184 120 214 204 266 122" fill="none" stroke="var(--kind)" strokeWidth="3.5"/>
      <path d="M150 186L188 142M266 122L246 176" stroke="var(--foreground)" strokeWidth="1.5" opacity=".6"/>
      <g fill="var(--card)" stroke="var(--kind)" strokeWidth="2.5"><rect x="145" y="181" width="10" height="10"/>
      <rect x="261" y="117" width="10" height="10"/><circle cx="188" cy="142" r="4.5"/><circle cx="246" cy="176" r="4.5"/></g>
    </>
    case "app": return <>
      <clipPath id={`${id}-aw`}><rect x="60" y="34" width="200" height="190" rx="14"/></clipPath>
      <g clipPath={`url(#${id}-aw)`}><rect x="60" y="34" width="200" height="190" rx="0" fill="var(--kind)" opacity="0.28"/><circle cx="212" cy="78" r="20" fill="var(--kind)"/>
      <path d="M60 168c34-44 62-50 92-20s70 12 108-24v100H60Z" fill="var(--kind)" opacity=".6"/>
      <rect x="82" y="66" width="84" height="13" rx="6.5" fill="var(--foreground)" opacity="0.85"/>
      <rect x="82" y="87" width="58" height="13" rx="6.5" fill="var(--foreground)" opacity="0.85"/>
      <rect x="82" y="112" width="46" height="16" rx="8" fill="var(--card)"/></g>
      <rect x="60" y="34" width="200" height="190" rx="14" fill="none" stroke="var(--kind)" strokeWidth="2.5"/>
      <path d="M224 132l10 32 7-13 14-4Z" fill="var(--foreground)" stroke="var(--card)" strokeWidth="3"/>
    </>
    case "word": return <>
      <path d="M90 26h108l36 36v160H90Z" fill="var(--card)" stroke="var(--kind)" strokeOpacity=".55" strokeWidth="2"/>
      <path d="M198 26v36h36Z" fill="var(--kind)" opacity=".4"/>
      <rect x="110" y="60" width="68" height="12" rx="3" fill="var(--kind)"/>
      <rect x="110" y="86" width="104" height="6" rx="3" fill="var(--foreground)" opacity="0.16"/>
      <rect x="110" y="99" width="92" height="6" rx="3" fill="var(--foreground)" opacity="0.16"/>
      <rect x="110" y="112" width="58" height="6" rx="3" fill="var(--foreground)" opacity="0.16"/>
      <path d="M108 115h62" stroke="var(--rose)" strokeWidth="2.5"/>
      <rect x="174" y="111" width="36" height="8" rx="3" fill="var(--kind)" opacity="0.75"/>
      <rect x="110" y="134" width="104" height="6" rx="3" fill="var(--foreground)" opacity="0.16"/>
      <rect x="110" y="147" width="80" height="6" rx="3" fill="var(--foreground)" opacity="0.16"/>
      <rect x="110" y="160" width="100" height="6" rx="3" fill="var(--foreground)" opacity="0.16"/>
      <path d="M240 100h44a8 8 0 0 1 8 8v22a8 8 0 0 1-8 8h-32l-12 10Z" fill="var(--kind)" opacity=".85"/>
      <rect x="251" y="111" width="30" height="5" rx="2.5" fill="#fff" opacity="0.95"/>
      <rect x="251" y="121" width="20" height="5" rx="2.5" fill="#fff" opacity="0.7"/>
    </>
    case "sheet": return <>
      <clipPath id={`${id}-sg`}><rect x="44" y="40" width="232" height="190" rx="9"/></clipPath>
      <g clipPath={`url(#${id}-sg)`}><rect x="44" y="40" width="232" height="190" rx="0" fill="var(--card)"/>
      <rect x="44" y="40" width="232" height="26" rx="0" fill="var(--kind)" opacity="0.75"/>
      <rect x="44" y="66" width="34" height="164" rx="0" fill="var(--kind)" opacity="0.14"/>
      <path d="M44 92h232M44 118h232M44 144h232M44 170h232M78 40v190M128 40v190M178 40v190M228 40v190" stroke="var(--kind)" strokeOpacity=".3" strokeWidth="1.5" fill="none"/>
      <rect x="86" y="75" width="30" height="6" rx="3" fill="var(--foreground)" opacity="0.3"/>
      <rect x="86" y="101" width="24" height="6" rx="3" fill="var(--foreground)" opacity="0.3"/>
      <rect x="86" y="127" width="32" height="6" rx="3" fill="var(--foreground)" opacity="0.3"/>
      <rect x="86" y="153" width="26" height="6" rx="3" fill="var(--foreground)" opacity="0.3"/>
      <rect x="138" y="75" width="30" height="6" rx="3" fill="var(--foreground)" opacity="0.3"/>
      <rect x="138" y="101" width="30" height="6" rx="3" fill="var(--foreground)" opacity="0.3"/>
      <rect x="138" y="127" width="30" height="6" rx="3" fill="var(--foreground)" opacity="0.3"/>
      <rect x="190" y="75" width="28" height="6" rx="3" fill="var(--foreground)" opacity="0.3"/>
      <rect x="190" y="153" width="28" height="6" rx="3" fill="var(--foreground)" opacity="0.3"/>
      <rect x="238" y="75" width="28" height="6" rx="3" fill="var(--foreground)" opacity="0.3"/>
      <rect x="238" y="101" width="24" height="6" rx="3" fill="var(--foreground)" opacity="0.3"/>
      <rect x="178" y="92" width="50" height="52" rx="0" fill="var(--kind)" opacity="0.22"/>
      <rect x="178" y="92" width="50" height="52" fill="none" stroke="var(--kind)" strokeWidth="3"/>
      <rect x="223" y="139" width="9" height="9" rx="1" fill="var(--kind)"/></g>
      <rect x="44" y="40" width="232" height="190" rx="9" fill="none" stroke="var(--kind)" strokeOpacity=".6" strokeWidth="2"/>
    </>
    case "pdf": return <>
      <rect x="128" y="24" width="122" height="160" rx="7" fill="var(--kind)" opacity="0.28"/>
      <rect x="82" y="36" width="132" height="184" rx="7" fill="var(--card)" stroke="var(--kind)" strokeOpacity=".55" strokeWidth="2"/>
      <rect x="98" y="54" width="66" height="11" rx="3" fill="var(--foreground)" opacity="0.7"/>
      <rect x="98" y="78" width="98" height="6" rx="3" fill="var(--foreground)" opacity="0.16"/>
      <rect x="95" y="88" width="86" height="13" rx="2" fill="var(--kind)" opacity="0.38"/>
      <rect x="98" y="91" width="80" height="6" rx="3" fill="var(--foreground)" opacity="0.4"/>
      <rect x="98" y="106" width="92" height="6" rx="3" fill="var(--foreground)" opacity="0.16"/>
      <rect x="98" y="119" width="64" height="6" rx="3" fill="var(--foreground)" opacity="0.16"/>
      <path d="M98 158c10-24 18-22 14-4s12-20 18-14-2 20 8 12 12-14 16-6 14 2 22-4" fill="none" stroke="var(--kind)" strokeWidth="3.5" strokeLinecap="round"/>
      <path d="M98 172h96" stroke="var(--foreground)" strokeWidth="1.5" opacity=".4"/>
      <rect x="196" y="56" width="54" height="24" rx="5" fill="var(--kind)"/>
      <g fill="#fff"><rect x="205" y="65" width="36" height="6" rx="3" fill="#fff"/></g>
    </>
    case "cad": return <>
      <path d="M0 0v200M23 0v200M46 0v200M69 0v200M92 0v200M115 0v200M138 0v200M161 0v200M184 0v200M207 0v200M230 0v200M253 0v200M276 0v200M299 0v200M322 0v200M0 8h320M0 31h320M0 54h320M0 77h320M0 100h320M0 123h320M0 146h320M0 169h320M0 192h320" stroke="var(--kind)" strokeOpacity=".16"/>
      <g fill="none" stroke="var(--kind)" strokeWidth="3"><path d="M92 58h96a42 42 0 0 1 0 84H92a10 10 0 0 1-10-10V68a10 10 0 0 1 10-10Z" fill="var(--card)"/><circle cx="188" cy="100" r="21"/><circle cx="188" cy="100" r="9" fill="var(--kind)"/>
      <rect x="98" y="76" width="44" height="48" rx="5"/></g>
      <path d="M188 40v120M160 100h92" stroke="var(--foreground)" strokeWidth="1.3" strokeDasharray="9 4 2 4" opacity=".6"/>
      <path d="M82 170h148M82 162v16M230 162v16M254 58v84M246 58h16M246 142h16" stroke="var(--foreground)" strokeWidth="1.6" opacity=".7" fill="none"/>
      <rect x="136" y="163" width="38" height="14" rx="3" fill="var(--card)"/>
      <rect x="141" y="167" width="28" height="6" rx="3" fill="var(--foreground)" opacity="0.7"/>
    </>
    case "fig": return <>
      <rect x="54" y="36" width="72" height="142" rx="13" fill="var(--card)" stroke="var(--kind)" strokeOpacity=".55" strokeWidth="2"/>
      <rect x="54" y="36" width="72" height="54" rx="13" fill="var(--kind)" opacity="0.4"/>
      <rect x="66" y="104" width="42" height="8" rx="4" fill="var(--foreground)" opacity="0.5"/>
      <rect x="66" y="120" width="48" height="6" rx="3" fill="var(--foreground)" opacity="0.16"/>
      <rect x="66" y="146" width="48" height="16" rx="8" fill="var(--kind)"/>
      <rect x="196" y="52" width="72" height="142" rx="13" fill="var(--card)" stroke="var(--kind)" strokeOpacity=".55" strokeWidth="2"/>
      <rect x="208" y="68" width="48" height="26" rx="6" fill="var(--kind)" opacity="0.3"/>
      <rect x="208" y="100" width="48" height="26" rx="6" fill="var(--kind)" opacity="0.3"/>
      <rect x="208" y="132" width="48" height="26" rx="6" fill="var(--kind)" opacity="0.3"/>
      <path d="M116 154C160 154 150 81 200 81" fill="none" stroke="var(--kind)" strokeWidth="3"/><circle cx="116" cy="154" r="6" fill="var(--card)" stroke="var(--kind)" strokeWidth="3"/>
      <path d="M194 73l12 8-12 8Z" fill="var(--kind)"/>
      <g fill="var(--kind)"><path d="M160 26l9 9-9 9-9-9Z"/>
      <path d="M148 38l9 9-9 9-9-9ZM172 38l9 9-9 9-9-9ZM160 50l9 9-9 9-9-9Z" opacity=".55"/></g>
    </>
    case "presentation": return <>
      <rect x="44" y="40" width="58" height="38" rx="5" fill="var(--kind)" opacity="0.75"/>
      <rect x="44" y="88" width="58" height="38" rx="5" fill="var(--card)" stroke="var(--kind)" strokeOpacity=".55" strokeWidth="2"/>
      <rect x="44" y="136" width="58" height="38" rx="5" fill="var(--card)" stroke="var(--kind)" strokeOpacity=".55" strokeWidth="2"/>
      <rect x="116" y="40" width="160" height="134" rx="8" fill="var(--card)" stroke="var(--kind)" strokeOpacity=".55" strokeWidth="2"/>
      <rect x="132" y="58" width="82" height="12" rx="6" fill="var(--kind)"/>
      <rect x="132" y="82" width="58" height="6" rx="3" fill="var(--foreground)" opacity="0.16"/>
      <rect x="132" y="95" width="48" height="6" rx="3" fill="var(--foreground)" opacity="0.16"/>
      <rect x="206" y="128" width="13" height="28" rx="2" fill="var(--kind)" opacity="0.4"/>
      <rect x="225" y="112" width="13" height="44" rx="2" fill="var(--kind)" opacity="0.7"/>
      <rect x="244" y="94" width="13" height="62" rx="2" fill="var(--kind)"/>
    </>
    // A file whose application is not known: a plain page.
    case "file": return <>
      <path d="M98 30h88l36 36v156H98Z" fill="var(--card)" stroke="var(--kind)" strokeOpacity=".55" strokeWidth="2"/>
      <path d="M186 30v36h36Z" fill="var(--kind)" opacity=".4"/>
      <path d="M118 92h84M118 112h70M118 132h84M118 152h50" stroke="var(--foreground)" strokeWidth="6" strokeLinecap="round" opacity=".16"/>
    </>
  }
}

/** The kind's drawing. It fills its frame; `className` sizes that. Hidden from assistive technology: the card names the item. */
export function KindArt({ kind, className }: { kind: ArtifactKind; className?: string }) {
  const id = useId()
  return <span aria-hidden="true" data-kind-art={kind} style={{ "--kind": kindAccent(kind).tint } as CSSProperties}
    className={cn("block overflow-hidden bg-[color-mix(in_srgb,var(--kind)_13%,var(--card))]", className)}>
    <svg viewBox="0 0 320 200" preserveAspectRatio="xMidYMid slice" className="block size-full" focusable="false">{drawing(kind, id)}</svg>
  </span>
}
