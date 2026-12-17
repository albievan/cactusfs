import { useId, type ReactNode } from 'react';

interface FormSectionProps {
  /** The short heading: "Access", "Sign-in". */
  title: string;
  /** One line under the heading that says what the section is for. */
  lead: string;
  /** Extra classes, for example `form-section-danger`. */
  className?: string;
  children: ReactNode;
}

/**
 * A part of a form (PLAN AN.1): a heading, one line of what it is for, and its
 * fields. Sections follow one another in a card, a line between them; the
 * region is named by its heading.
 */
export function FormSection({ title, lead, className, children }: FormSectionProps) {
  const id = useId();
  return (
    <section className={`form-section${className === undefined ? '' : ` ${className}`}`} aria-labelledby={id}>
      <h3 id={id} className="form-section-title">
        {title}
      </h3>
      <p className="form-section-lead">{lead}</p>
      {children}
    </section>
  );
}
