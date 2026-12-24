/** What the server keeps as a picture: a copy without the place where it was taken. */
export const isPicture = ({ name, type }: Pick<File, "name" | "type">): boolean => /^image\/(?!svg)/.test(type) || /\.(?:jpe?g|png|gif|webp|hei[cf]|avif|tiff?|bmp)$/i.test(name)
